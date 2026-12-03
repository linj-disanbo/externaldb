package database

import (
	"fmt"
	"strings"
)

// 块内批量写：按块事务（BeginBlock）里，SaveTransaction / SaveEvent /
// UpdateTokenBalance / UpsertAllowance 只把行攒在内存里，CommitBlock 时按依赖顺序
// 展开成多行 INSERT（每张表 1 条语句），把「每块几十次往返」压成个位数。
//
// 不进缓冲的写：
//   - contracts：后面 transactions/events/token_balances/token_allowances 都有外键指向它，
//     而且块内还要 GetContractByAddress 立刻读到，所以合约一律即时写。
//   - DeleteBlockData / DeleteAllowance：删除即时执行（DeleteAllowance 会先把同键的
//     待写行丢掉，避免提交时把已删的授权又插回去）。
//
// 同一事务内可见性：MySQL 里事务能看到自己未提交的写入，所以缓冲不影响块内的外键校验。
// 失败即回滚：CommitBlock 刷写出错会回滚整个块事务并清空缓冲，上层重试该 seq（写库幂等）。

// batching 报告当前是否处于按块事务：事务内的 Save* 先入内存，提交时批量落库。
func (db *DB) batching() bool { return db.tx != nil }

// maxRowsPerInsert 单条多行 INSERT 的最大行数，防止超过 max_allowed_packet / 语句过长。
const maxRowsPerInsert = 200

// balanceKind token_balances 待写行的语义：
// balanceSet 覆盖 balance；balanceTouch 只更新 last_tx_*，不覆盖 balance（余额交给 balanceRefresher）。
type balanceKind int

const (
	balanceSet balanceKind = iota
	balanceTouch
)

type pendingTx struct {
	tx                              Transaction
	valueStr, gasPriceStr, txFeeStr interface{}
}

type pendingEvent struct {
	ev                  Event
	valueStr, amountStr interface{}
}

type pendingBalance struct {
	kind        balanceKind
	address     string
	contract    string
	balanceStr  string // 仅 balanceSet 使用
	txHash      string
	blockNumber uint64
}

type pendingAllowance struct {
	owner, spender, contract, amountStr, txHash string
	blockNumber                                 uint64
}

// batchBuffer 块内累积的待写行。
type batchBuffer struct {
	txs        []pendingTx
	events     []pendingEvent
	balances   []pendingBalance
	allowances []pendingAllowance
}

func (b *batchBuffer) empty() bool {
	return len(b.txs) == 0 && len(b.events) == 0 && len(b.balances) == 0 && len(b.allowances) == 0
}

func (b *batchBuffer) reset() { *b = batchBuffer{} }

// enqueueTransaction 攒一条 transactions 行（DECIMAL 字段在这里就转成字符串/ nil）。
func (db *DB) enqueueTransaction(tx *Transaction) {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	row := pendingTx{tx: *tx}
	if tx.Value != nil {
		row.valueStr = clampAmountForDB(tx.Value).String()
	}
	if tx.GasPrice != nil {
		row.gasPriceStr = tx.GasPrice.String()
	}
	if tx.TxFee != nil {
		row.txFeeStr = tx.TxFee.String()
	}
	db.batch.txs = append(db.batch.txs, row)
}

// enqueueEvent 攒一条 events 行。
func (db *DB) enqueueEvent(ev *Event) {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	row := pendingEvent{ev: *ev}
	if ev.Value != nil {
		row.valueStr = clampAmountForDB(ev.Value).String()
	}
	if ev.Amount != nil {
		row.amountStr = clampAmountForDB(ev.Amount).String()
	}
	db.batch.events = append(db.batch.events, row)
}

// enqueueBalance 攒一条 token_balances 行。
func (db *DB) enqueueBalance(kind balanceKind, address, contractAddress, balanceStr, txHash string, blockNumber uint64) {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	db.batch.balances = append(db.batch.balances, pendingBalance{
		kind:        kind,
		address:     address,
		contract:    contractAddress,
		balanceStr:  balanceStr,
		txHash:      txHash,
		blockNumber: blockNumber,
	})
}

// enqueueAllowance 攒一条 token_allowances 行。
func (db *DB) enqueueAllowance(owner, spender, contractAddress, amountStr, txHash string, blockNumber uint64) {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	db.batch.allowances = append(db.batch.allowances, pendingAllowance{
		owner:       owner,
		spender:     spender,
		contract:    contractAddress,
		amountStr:   amountStr,
		txHash:      txHash,
		blockNumber: blockNumber,
	})
}

// dropPendingAllowance 丢掉同键的待写授权行（DeleteAllowance 前调用）。
func (db *DB) dropPendingAllowance(owner, spender, contractAddress string) {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	if len(db.batch.allowances) == 0 {
		return
	}
	kept := db.batch.allowances[:0]
	for _, a := range db.batch.allowances {
		if a.owner == owner && a.spender == spender && a.contract == contractAddress {
			continue
		}
		kept = append(kept, a)
	}
	db.batch.allowances = kept
}

// clearBatch 清空缓冲（回滚/提交后调用）。
func (db *DB) clearBatch() {
	db.batchMu.Lock()
	defer db.batchMu.Unlock()
	db.batch.reset()
}

// flushBatch 把缓冲展开成多行 INSERT。顺序按外键依赖：
// transactions 先于 events（events.tx_hash → transactions.tx_hash），
// balances/allowances 依赖 contracts（contracts 已即时写入）。
func (db *DB) flushBatch() error {
	db.batchMu.Lock()
	buf := db.batch
	db.batch.reset()
	db.batchMu.Unlock()

	if buf.empty() {
		return nil
	}
	if err := db.flushTransactions(buf.txs); err != nil {
		return err
	}
	if err := db.flushEvents(buf.events); err != nil {
		return err
	}
	if err := db.flushBalances(buf.balances); err != nil {
		return err
	}
	return db.flushAllowances(buf.allowances)
}

const transactionInsertHead = `INSERT INTO transactions (
		tx_hash, block_number, block_hash, block_time, tx_index,
		from_address, to_address, contract_address, func_selector, func_name,
		value, gas_limit, gas_used, gas_price, tx_fee, status, tx_data
	) VALUES `

const transactionUpsertTail = ` ON DUPLICATE KEY UPDATE
		status = VALUES(status),
		gas_used = VALUES(gas_used),
		func_selector = IF(VALUES(func_selector) != '', VALUES(func_selector), func_selector),
		func_name = IF(VALUES(func_name) != '', VALUES(func_name), func_name),
		updated_at = CURRENT_TIMESTAMP`

func (db *DB) flushTransactions(rows []pendingTx) error {
	for start := 0; start < len(rows); start += maxRowsPerInsert {
		end := min(start+maxRowsPerInsert, len(rows))
		chunk := rows[start:end]

		var sb strings.Builder
		sb.WriteString(transactionInsertHead)
		args := make([]interface{}, 0, len(chunk)*17)
		for i := range chunk {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			r := &chunk[i]
			args = append(args,
				r.tx.TxHash, r.tx.BlockNumber, r.tx.BlockHash, r.tx.BlockTime, r.tx.TxIndex,
				r.tx.FromAddress, r.tx.ToAddress, r.tx.ContractAddress, r.tx.FuncSelector, r.tx.FuncName,
				r.valueStr, r.tx.GasLimit, r.tx.GasUsed, r.gasPriceStr, r.txFeeStr, r.tx.Status, r.tx.TxData,
			)
		}
		sb.WriteString(transactionUpsertTail)
		if _, err := db.exec(sb.String(), args...); err != nil {
			return fmt.Errorf("batch insert transactions (%d rows): %w", len(chunk), err)
		}
	}
	return nil
}

const eventInsertHead = `INSERT INTO events (
		tx_hash, block_number, block_time, log_index, contract_address,
		event_name, event_signature, from_address, to_address, value,
		owner_address, spender_address, amount, topic0, topic1, topic2, topic3, data
	) VALUES `

const eventUpsertTail = ` ON DUPLICATE KEY UPDATE
		value = VALUES(value),
		amount = VALUES(amount)`

func (db *DB) flushEvents(rows []pendingEvent) error {
	for start := 0; start < len(rows); start += maxRowsPerInsert {
		end := min(start+maxRowsPerInsert, len(rows))
		chunk := rows[start:end]

		var sb strings.Builder
		sb.WriteString(eventInsertHead)
		args := make([]interface{}, 0, len(chunk)*18)
		for i := range chunk {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			r := &chunk[i]
			args = append(args,
				r.ev.TxHash, r.ev.BlockNumber, r.ev.BlockTime, r.ev.LogIndex, r.ev.ContractAddress,
				r.ev.EventName, r.ev.EventSignature, r.ev.FromAddress, r.ev.ToAddress, r.valueStr,
				r.ev.OwnerAddress, r.ev.SpenderAddress, r.amountStr, r.ev.Topic0, r.ev.Topic1,
				r.ev.Topic2, r.ev.Topic3, r.ev.Data,
			)
		}
		sb.WriteString(eventUpsertTail)
		if _, err := db.exec(sb.String(), args...); err != nil {
			return fmt.Errorf("batch insert events (%d rows): %w", len(chunk), err)
		}
	}
	return nil
}

const balanceSetHead = `INSERT INTO token_balances (
		address, contract_address, balance, last_tx_hash, last_tx_block_number
	) VALUES `

const balanceSetTail = ` ON DUPLICATE KEY UPDATE
		balance = VALUES(balance),
		last_tx_hash = VALUES(last_tx_hash),
		last_tx_block_number = VALUES(last_tx_block_number),
		last_updated_at = CURRENT_TIMESTAMP`

const balanceTouchHead = `INSERT INTO token_balances (
		address, contract_address, balance, last_tx_hash, last_tx_block_number
	) VALUES `

const balanceTouchTail = ` ON DUPLICATE KEY UPDATE
		last_tx_hash = VALUES(last_tx_hash),
		last_tx_block_number = VALUES(last_tx_block_number),
		last_updated_at = CURRENT_TIMESTAMP`

// flushBalances 按 kind 分组连续段发语句，保持块内“先 touch 后 set”的先后语义。
func (db *DB) flushBalances(rows []pendingBalance) error {
	for start := 0; start < len(rows); {
		kind := rows[start].kind
		end := start
		for end < len(rows) && rows[end].kind == kind {
			end++
		}
		for s := start; s < end; s += maxRowsPerInsert {
			e := min(s+maxRowsPerInsert, end)
			if err := db.flushBalanceChunk(rows[s:e], kind); err != nil {
				return err
			}
		}
		start = end
	}
	return nil
}

func (db *DB) flushBalanceChunk(chunk []pendingBalance, kind balanceKind) error {
	var sb strings.Builder
	args := make([]interface{}, 0, len(chunk)*5)
	if kind == balanceSet {
		sb.WriteString(balanceSetHead)
	} else {
		sb.WriteString(balanceTouchHead)
	}
	for i := range chunk {
		if i > 0 {
			sb.WriteString(",")
		}
		if kind == balanceSet {
			sb.WriteString("(?,?,?,?,?)")
			args = append(args, chunk[i].address, chunk[i].contract, chunk[i].balanceStr, chunk[i].txHash, chunk[i].blockNumber)
		} else {
			sb.WriteString("(?,?,'0',?,?)")
			args = append(args, chunk[i].address, chunk[i].contract, chunk[i].txHash, chunk[i].blockNumber)
		}
	}
	if kind == balanceSet {
		sb.WriteString(balanceSetTail)
	} else {
		sb.WriteString(balanceTouchTail)
	}
	if _, err := db.exec(sb.String(), args...); err != nil {
		return fmt.Errorf("batch upsert token_balances (%d rows, kind=%d): %w", len(chunk), kind, err)
	}
	return nil
}

const allowanceInsertHead = `INSERT INTO token_allowances (
		owner, spender, contract_address, amount, last_tx_hash, last_block_number
	) VALUES `

const allowanceUpsertTail = ` ON DUPLICATE KEY UPDATE
		amount = VALUES(amount),
		last_tx_hash = VALUES(last_tx_hash),
		last_block_number = VALUES(last_block_number),
		last_updated_at = CURRENT_TIMESTAMP`

func (db *DB) flushAllowances(rows []pendingAllowance) error {
	for start := 0; start < len(rows); start += maxRowsPerInsert {
		end := min(start+maxRowsPerInsert, len(rows))
		chunk := rows[start:end]

		var sb strings.Builder
		sb.WriteString(allowanceInsertHead)
		args := make([]interface{}, 0, len(chunk)*6)
		for i := range chunk {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?)")
			args = append(args, chunk[i].owner, chunk[i].spender, chunk[i].contract, chunk[i].amountStr, chunk[i].txHash, chunk[i].blockNumber)
		}
		sb.WriteString(allowanceUpsertTail)
		if _, err := db.exec(sb.String(), args...); err != nil {
			return fmt.Errorf("batch upsert token_allowances (%d rows): %w", len(chunk), err)
		}
	}
	return nil
}

// SaveSeqMarkers 批量写 seq marker，并在同一批里把 scan_progress 更新成最后一个 marker。
// 一次 2 条语句完成（scanner 每 N 块调用一次），替代每块 2 次往返。
// progress 为 nil 时只写 marker。
func (db *DB) SaveSeqMarkers(markers []*SeqMarker, progress *ScanProgress) error {
	if len(markers) == 0 && progress == nil {
		return nil
	}
	if err := db.InitScanSeqMarkerTable(); err != nil {
		return fmt.Errorf("init scan_seq_marker: %w", err)
	}
	if len(markers) > 0 {
		var sb strings.Builder
		sb.WriteString(`INSERT INTO scan_seq_marker (seq, height, hash, type) VALUES `)
		args := make([]interface{}, 0, len(markers)*4)
		for i, m := range markers {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?)")
			args = append(args, m.Seq, m.Height, m.Hash, m.Type)
		}
		sb.WriteString(` ON DUPLICATE KEY UPDATE
			height = VALUES(height),
			hash = VALUES(hash),
			type = VALUES(type)`)
		if _, err := db.exec(sb.String(), args...); err != nil {
			return fmt.Errorf("batch insert seq markers (%d rows): %w", len(markers), err)
		}
	}
	if progress == nil {
		return nil
	}
	if err := db.InitScanProgressTable(); err != nil {
		return fmt.Errorf("init scan_progress: %w", err)
	}
	query := `INSERT INTO scan_progress (
		id, last_block_number, last_block_hash, last_block_time, processed_tx_count
	) VALUES (1, ?, ?, ?, ?)
	ON DUPLICATE KEY UPDATE
		last_block_number = VALUES(last_block_number),
		last_block_hash = VALUES(last_block_hash),
		last_block_time = VALUES(last_block_time),
		processed_tx_count = VALUES(processed_tx_count),
		updated_at = CURRENT_TIMESTAMP`
	_, err := db.exec(query,
		progress.LastBlockNumber,
		progress.LastBlockHash,
		progress.LastBlockTime,
		progress.ProcessedTxCount,
	)
	return err
}
