//go:build integration

// MySQL 集成测试：块内批量写（多行 INSERT）与回滚语义。
//
//	docker run -d --rm --name exdb-batch-mysql -e MYSQL_ROOT_PASSWORD=testpw \
//	  -e MYSQL_DATABASE=token_scanner -p 127.0.0.1:13307:3306 mysql:8.0
//	TEST_DSN='root:testpw@tcp(127.0.0.1:13307)/token_scanner?charset=utf8mb4&parseTime=True&loc=Local' \
//	  go test -tags=integration ./erc20/database/ -run Batch -v
package database

import (
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

// prepareBatchTables 清掉本次用到的表并用 schema.sql 重建（contracts/transactions/events
// 这些表由 schema.sql 建，不归 InitTables 管）。
func prepareBatchTables(t *testing.T, db *DB) {
	t.Helper()
	for _, q := range []string{
		`DROP TABLE IF EXISTS events`,
		`DROP TABLE IF EXISTS transactions`,
		`DROP TABLE IF EXISTS token_balances`,
		`DROP TABLE IF EXISTS token_allowances`,
		`DROP TABLE IF EXISTS contracts`,
		`DROP TABLE IF EXISTS scan_seq_marker`,
		`DROP TABLE IF EXISTS scan_progress`,
	} {
		if _, err := db.conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	loadSchema(t, db)
	// 表已存在：建表标记置位，避免后续 Save* 再跑 DDL（只关心 INSERT 语句数）
	db.seqMarkerReady.Store(true)
	db.scanProgressReady.Store(true)
	db.tokenAllowancesReady.Store(true)
}

// loadSchema 执行 erc20/database/schema.sql（建表 DDL 的权威来源）。
func loadSchema(t *testing.T, db *DB) {
	t.Helper()
	raw, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatalf("read schema.sql: %v", err)
	}
	var sb strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}
	for _, stmt := range strings.Split(sb.String(), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.conn.Exec(stmt); err != nil {
			t.Fatalf("exec schema stmt %.80q: %v", stmt, err)
		}
	}
}

// insertStatements 统计 INSERT 语句执行次数（Com_insert 按语句计数，多行批插算 1 条）。
// 注意：performance_schema 的 digest 汇总里看不到驱动走二进制协议的 DML，这里用全局状态计数器。
func insertStatements(t *testing.T, db *DB) int64 {
	t.Helper()
	var name string
	var n int64
	if err := db.conn.QueryRow(`SHOW GLOBAL STATUS LIKE 'Com_insert'`).Scan(&name, &n); err != nil {
		t.Fatalf("Com_insert: %v", err)
	}
	return n
}

// commitCount 统计 COMMIT 次数。
func commitCount(t *testing.T, db *DB) int64 {
	t.Helper()
	var name string
	var n int64
	if err := db.conn.QueryRow(`SHOW GLOBAL STATUS LIKE 'Com_commit'`).Scan(&name, &n); err != nil {
		t.Fatalf("Com_commit: %v", err)
	}
	return n
}

func countRows(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.conn.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM %s", table)).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestBatchBlockWritesOneStatementPerTable 一个块里 60 行数据只发个位数 INSERT 语句，数据完整落库。
func TestBatchBlockWritesOneStatementPerTable(t *testing.T) {
	db := testDB(t)
	prepareBatchTables(t, db)

	// 合约是即时写（FK 依赖 + 块内要读）
	if err := db.SaveContract(&Contract{
		ContractAddress: "0xtoken", ContractName: "T", ContractSymbol: "TT",
		ContractType: "ERC20", Decimals: 18, DeployBlockTime: time.Unix(1700000000, 0),
	}); err != nil {
		t.Fatalf("SaveContract: %v", err)
	}

	beforeInserts := insertStatements(t, db)
	beforeCommits := commitCount(t, db)

	fresh, err := db.BeginBlock()
	if err != nil || !fresh {
		t.Fatalf("BeginBlock: fresh=%v err=%v", fresh, err)
	}

	// 恒等：事务内能立刻读到即时写的合约
	if c, err := db.GetContractByAddress("0xtoken"); err != nil || c == nil {
		t.Fatalf("块内应能读到合约: c=%v err=%v", c, err)
	}

	blockTime := time.Unix(1700000000, 0)
	for i := 0; i < 20; i++ {
		hash := fmt.Sprintf("0xtx%02d", i)
		if err := db.SaveTransaction(&Transaction{
			TxHash: hash, BlockNumber: 100, BlockHash: "0xb", BlockTime: blockTime,
			TxIndex: uint(i), FromAddress: "0xa", ToAddress: "0xb",
			ContractAddress: "0xtoken", FuncSelector: "0xdeadbeef",
			Value: big.NewInt(int64(i)), Status: 1,
		}); err != nil {
			t.Fatalf("SaveTransaction: %v", err)
		}
		if err := db.SaveEvent(&Event{
			TxHash: hash, BlockNumber: 100, BlockTime: blockTime, LogIndex: uint(i),
			ContractAddress: "0xtoken", EventName: "Transfer", Value: big.NewInt(int64(i)),
		}); err != nil {
			t.Fatalf("SaveEvent: %v", err)
		}
		if err := db.UpdateTokenBalance(fmt.Sprintf("0xholder%d", i%5), "0xtoken", big.NewInt(1000), hash, 100); err != nil {
			t.Fatalf("UpdateTokenBalance: %v", err)
		}
		if err := db.UpsertAllowance("0xa", "0xspender", "0xtoken", big.NewInt(50), hash, 100); err != nil {
			t.Fatalf("UpsertAllowance: %v", err)
		}
	}
	// 同一 kind 的写连续出现才能合成一条语句（交替出现会按“连续段”分组，
	// 这样保持块内先后语义，见 batch.go）。生产上 skipInlineBalanceUpdate=false，
	// 余额写都是 balanceSet，不会交替。
	for i := 0; i < 5; i++ {
		if err := db.UpsertTokenBalanceMetadata(fmt.Sprintf("0xother%d", i), "0xtoken", "0xtxmeta", 100); err != nil {
			t.Fatalf("UpsertTokenBalanceMetadata: %v", err)
		}
	}

	if err := db.CommitBlock(fresh); err != nil {
		t.Fatalf("CommitBlock: %v", err)
	}

	afterInserts := insertStatements(t, db)
	// transactions/events/token_balances(set)/token_balances(touch)/token_allowances = 5 条
	if got := afterInserts - beforeInserts; got > 6 {
		t.Fatalf("一个块 100 行数据发了 %d 条 INSERT，want <= 6（批量没生效）", got)
	}
	if got := afterInserts - beforeInserts; got == 0 {
		t.Fatalf("没有发出 INSERT，批量写丢数据了")
	}
	if got := commitCount(t, db) - beforeCommits; got != 1 {
		t.Fatalf("一个块提交了 %d 次，want 1", got)
	}

	if n := countRows(t, db, "transactions"); n != 20 {
		t.Fatalf("transactions = %d, want 20", n)
	}
	if n := countRows(t, db, "events"); n != 20 {
		t.Fatalf("events = %d, want 20", n)
	}
	if n := countRows(t, db, "token_balances"); n != 10 {
		t.Fatalf("token_balances = %d, want 10", n)
	}
	var metaBal string
	if err := db.conn.QueryRow(`SELECT balance FROM token_balances WHERE address='0xother0' AND contract_address='0xtoken'`).Scan(&metaBal); err != nil || metaBal != "0" {
		t.Fatalf("metadata 行 balance = %q err=%v, want 0", metaBal, err)
	}
	if n := countRows(t, db, "token_allowances"); n != 1 {
		t.Fatalf("token_allowances = %d, want 1（同键合并成一行）", n)
	}
}

// TestBatchRollbackDiscardsRows 回滚后缓冲清空、库里没有半截数据。
func TestBatchRollbackDiscardsRows(t *testing.T) {
	db := testDB(t)
	prepareBatchTables(t, db)
	if err := db.EnsureContract("0xtoken"); err != nil {
		t.Fatalf("EnsureContract: %v", err)
	}

	fresh, err := db.BeginBlock()
	if err != nil || !fresh {
		t.Fatalf("BeginBlock: fresh=%v err=%v", fresh, err)
	}
	if err := db.SaveTransaction(&Transaction{TxHash: "0xtx1", BlockNumber: 7, BlockTime: time.Now(), ContractAddress: "0xtoken"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveEvent(&Event{TxHash: "0xtx1", BlockNumber: 7, BlockTime: time.Now(), ContractAddress: "0xtoken", LogIndex: 0}); err != nil {
		t.Fatal(err)
	}
	db.RollbackBlock(fresh)

	if n := countRows(t, db, "transactions"); n != 0 {
		t.Fatalf("回滚后 transactions = %d, want 0", n)
	}
	if n := countRows(t, db, "events"); n != 0 {
		t.Fatalf("回滚后 events = %d, want 0", n)
	}
}

// TestBatchBalanceLastWriteWins 同一块内先 touch 再 set：提交后 balance 是 set 的值。
func TestBatchBalanceLastWriteWins(t *testing.T) {
	db := testDB(t)
	prepareBatchTables(t, db)
	if err := db.EnsureContract("0xtoken"); err != nil {
		t.Fatalf("EnsureContract: %v", err)
	}

	fresh, err := db.BeginBlock()
	if err != nil || !fresh {
		t.Fatalf("BeginBlock: fresh=%v err=%v", fresh, err)
	}
	if err := db.UpsertTokenBalanceMetadata("0xholder", "0xtoken", "0xtx1", 10); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTokenBalance("0xholder", "0xtoken", big.NewInt(777), "0xtx2", 11); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitBlock(fresh); err != nil {
		t.Fatalf("CommitBlock: %v", err)
	}

	var bal string
	if err := db.conn.QueryRow(`SELECT balance FROM token_balances WHERE address='0xholder' AND contract_address='0xtoken'`).Scan(&bal); err != nil {
		t.Fatalf("query balance: %v", err)
	}
	if bal != "777" {
		t.Fatalf("balance = %s, want 777（块内后写覆盖）", bal)
	}
}

// TestBatchDeleteAllowanceDropsPending 块内先 upsert 再删：提交后该行不应复活。
func TestBatchDeleteAllowanceDropsPending(t *testing.T) {
	db := testDB(t)
	prepareBatchTables(t, db)
	if err := db.EnsureContract("0xtoken"); err != nil {
		t.Fatalf("EnsureContract: %v", err)
	}

	fresh, err := db.BeginBlock()
	if err != nil || !fresh {
		t.Fatalf("BeginBlock: fresh=%v err=%v", fresh, err)
	}
	if err := db.UpsertAllowance("0xowner", "0xspender", "0xtoken", big.NewInt(100), "0xtx1", 5); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteAllowance("0xowner", "0xspender", "0xtoken"); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitBlock(fresh); err != nil {
		t.Fatalf("CommitBlock: %v", err)
	}
	if n := countRows(t, db, "token_allowances"); n != 0 {
		t.Fatalf("token_allowances = %d, want 0（删除被批量写复活了）", n)
	}

	// 反过来：先删再 upsert，提交后应有 1 行
	fresh, err = db.BeginBlock()
	if err != nil || !fresh {
		t.Fatalf("BeginBlock: fresh=%v err=%v", fresh, err)
	}
	if err := db.DeleteAllowance("0xowner", "0xspender", "0xtoken"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAllowance("0xowner", "0xspender", "0xtoken", big.NewInt(9), "0xtx2", 6); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitBlock(fresh); err != nil {
		t.Fatalf("CommitBlock: %v", err)
	}
	if n := countRows(t, db, "token_allowances"); n != 1 {
		t.Fatalf("token_allowances = %d, want 1", n)
	}
}

// TestSaveSeqMarkersBatch 多个 marker + progress 一次写；游标 = 最大值。
func TestSaveSeqMarkersBatch(t *testing.T) {
	db := testDB(t)
	prepareBatchTables(t, db)

	ms := make([]*SeqMarker, 0, 25)
	for i := uint64(1); i <= 25; i++ {
		ms = append(ms, &SeqMarker{Seq: 1000 + i, Height: 500 + i, Hash: "0xh", Type: 1})
	}
	prog := &ScanProgress{LastBlockNumber: 525, LastBlockHash: "0xh", LastBlockTime: time.Unix(1700000000, 0)}
	if err := db.SaveSeqMarkers(ms, prog); err != nil {
		t.Fatalf("SaveSeqMarkers: %v", err)
	}
	if n := countRows(t, db, "scan_seq_marker"); n != 25 {
		t.Fatalf("scan_seq_marker = %d, want 25", n)
	}
	m, err := db.MaxSeqMarker()
	if err != nil || m == nil || m.Seq != 1025 {
		t.Fatalf("游标 = %+v err=%v, want seq=1025", m, err)
	}
	p, err := db.GetScanProgress()
	if err != nil || p == nil || p.LastBlockNumber != 525 {
		t.Fatalf("scan_progress = %+v err=%v, want last_block=525", p, err)
	}
}
