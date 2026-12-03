package engine

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"strings"
	"time"

	chain33types "github.com/33cn/chain33/types"
	"github.com/33cn/externaldb/erc20/blockalign"
	"github.com/33cn/externaldb/erc20/config"
	"github.com/33cn/externaldb/erc20/database"
	"github.com/33cn/externaldb/erc20/erc20abi/generated"
	"github.com/33cn/externaldb/erc20/txparser"
	"github.com/33cn/externaldb/erc20/tz"
	"github.com/33cn/externaldb/lib/esdoc/block"
	"github.com/33cn/externaldb/lib/schema"
	"google.golang.org/grpc"
)

// normalizeAddress 规范化地址，统一转换为小写
// 以太坊地址是大小写不敏感的，统一转换为小写便于比较和查询
func normalizeAddress(address string) string {
	if address == "" {
		return address
	}
	// 保持0x前缀，将后面的字符转换为小写
	if strings.HasPrefix(address, "0x") || strings.HasPrefix(address, "0X") {
		return "0x" + strings.ToLower(address[2:])
	}
	return strings.ToLower(address)
}

// contractCacheEntry 缓存合约检测结果，避免对同一地址重复发起 RPC。
// 同时服务 getTokenInfo（token 元数据）和 checkERC20BySelector（ERC20 判定）。
type contractCacheEntry struct {
	info    *TokenInfo // token 元数据（name/symbol/decimals），nil 表示未获取
	isERC20 bool       // checkERC20BySelector 的结果
	checked bool       // 是否已执行过 checkERC20BySelector
}

// Process 业务处理模块
type Process struct {
	cli        *Client
	StartPoint uint64
	EndPoint   uint64
	EnableDB   bool
	DBDSN      string
	db         *database.DB
	NodeURL    string
	Symbol     string                     // 主币符号（[chain].symbol），用于主币转账记录行
	grpcClient chain33types.Chain33Client // chain33 gRPC，用于按 seq 读取区块
	grpcConn   *grpc.ClientConn           // gRPC 连接，用于清理

	SkipInlineBalanceUpdate bool // 为 true 时不扫块内联 balanceOf，依赖占位行 + balance_refresher

	// FixMode 为 true 时进入区间修复模式（-mode fix）：只处理 [StartPoint, EndPoint] 闭区间，
	// 不读/写 scan_progress 与 scan_seq_marker（不影响线上 scanner 的断点续扫），处理完即返回。
	FixMode bool

	// contractCache 进程级合约缓存，避免同一地址反复发起 eth_call/eth_getCode。
	// scanner 主循环单线程，无需加锁。
	contractCache map[common.Address]*contractCacheEntry

	// seq marker / scan_progress 缓冲：每 seqMarkerFlushEvery 块写一次，
	// 把每块两次往返降为每 N 块两条语句。崩溃最多重放 N 块（写库幂等）。
	SeqMarkerFlushEvery int
	pendingMarkers      []*database.SeqMarker
	pendingProgress     *database.ScanProgress
}

// seqMarkerFlushEvery 取 marker 落库间隔（默认 25 块）。
func (p *Process) seqMarkerFlushEvery() int {
	if p.SeqMarkerFlushEvery > 0 {
		return p.SeqMarkerFlushEvery
	}
	return 25
}

// inBlockTx 报告是否要给整块（数据 + marker/progress）开事务。
func (p *Process) inBlockTx() bool {
	return !p.FixMode && p.EnableDB && p.db != nil
}

// appendSeqMarker 记一条待写 marker；攒够 seqMarkerFlushEvery 块就落库。
func (p *Process) appendSeqMarker(m *database.SeqMarker, progress *database.ScanProgress) {
	p.pendingMarkers = append(p.pendingMarkers, m)
	p.pendingProgress = progress
	if len(p.pendingMarkers) >= p.seqMarkerFlushEvery() {
		p.flushSeqMarkers()
	}
}

// flushSeqMarkers 批量写 marker + scan_progress。失败保留缓冲，下轮/退出前再试。
func (p *Process) flushSeqMarkers() {
	if p.db == nil || len(p.pendingMarkers) == 0 {
		return
	}
	if err := p.db.SaveSeqMarkers(p.pendingMarkers, p.pendingProgress); err != nil {
		log.Error("Failed to save seq markers, will retry", "err", err, "count", len(p.pendingMarkers))
		return
	}
	p.pendingMarkers = p.pendingMarkers[:0]
	p.pendingProgress = nil
}

// Init 初始化模块
func (p *Process) Init() {
	if p.cli == nil {
		p.cli = new(Client)
	}
	p.cli.ConnectEth(p.NodeURL)

	// 初始化进程级合约缓存
	p.contractCache = make(map[common.Address]*contractCacheEntry)

	// 初始化数据库连接
	if p.EnableDB {
		var err error
		p.db, err = database.NewDB(p.DBDSN)
		if err != nil {
			log.Error("[Init] Failed to connect to database, database write will be disabled", "err", err)
			p.EnableDB = false
		} else {
			log.Info("[Init] Database connected")
			// 建表只做一次：之后 SaveSeqMarker / UpdateScanProgress / UpsertAllowance
			// 这些热路径里的 Init*Table 直接返回，不再每块每笔执行 CREATE TABLE IF NOT EXISTS。
			if err := p.db.InitTables(); err != nil {
				log.Error("[Init] init tables failed (will retry on first use)", "err", err)
			}
			// 普通主币转账统一指向该哨兵地址（见 database.NativeTransferAddress），
			// 先确保记录行存在，避免每笔转账都去 INSERT。
			if err := p.db.EnsureNativeTransferContract("", p.Symbol); err != nil {
				log.Error("[Init] ensure native transfer contract failed", "err", err)
			}
			if p.FixMode {
				log.Info("[Init] fix mode: skipping scan_progress read, using -s/-e range",
					"startPoint", p.StartPoint)
			} else {
				// 读取上次处理的进度
				progress, err := p.db.GetScanProgress()
				if err != nil {
					log.Warn("[Init] Failed to get scan progress, will start from configured start point", "err", err, "startPoint", p.StartPoint)
				} else if progress != nil {
					// 如果存在进度记录，从上次处理的高度+1开始
					p.StartPoint = progress.LastBlockNumber + 1
					log.Info("[Init] Resuming scan from last processed block",
						"lastBlock", progress.LastBlockNumber,
						"startBlock", p.StartPoint)
				} else {
					log.Info("[Init] No previous progress found, starting from configured start point", "startPoint", p.StartPoint)
				}
			}
		}
	}
}

// resumeFromSeqMarker 用 append-only 的 scan_seq_marker 恢复游标（游标 = max(seq)）。
// 返回 false 表示还没有 marker（首次运行或从老版本升级），调用方再走 alignScanStart 兜底。
func (p *Process) resumeFromSeqMarker() bool {
	if p.FixMode || !p.EnableDB || p.db == nil {
		return false
	}
	m, err := p.db.MaxSeqMarker()
	if err != nil {
		log.Warn("[Init] Failed to read scan_seq_marker, fallback to scan_progress height", "err", err)
		return false
	}
	if m == nil {
		log.Info("[Init] No seq marker found, fallback to scan_progress height")
		return false
	}
	p.StartPoint = m.Seq + 1
	log.Info("[Init] Resuming scan from seq marker",
		"lastSeq", m.Seq, "lastHeight", m.Height, "lastType", m.Type, "nextSeq", p.StartPoint)
	return true
}

// alignScanStart 启动时对齐 seq 和 height。
// scan_progress 存的是 height，但 GetBlockBySeq 按 seq 查询。
// 从 scan_progress 读到 lastH 后，查节点获取 lastH+1 对应的 seq，
// 计算 delta = seq - height，调整 StartPoint。
func (p *Process) alignScanStart() {
	if p.FixMode || !p.EnableDB || p.db == nil {
		return
	}
	progress, err := p.db.GetScanProgress()
	if err != nil {
		log.Warn("[Init] align: get scan progress failed", "err", err)
		return
	}
	if progress == nil || progress.LastBlockNumber == 0 {
		return
	}
	lastH := int64(progress.LastBlockNumber)
	nextH := lastH + 1

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. 按 height 获取 block hash
	hashReply, err := p.grpcClient.GetBlockHash(ctx, &chain33types.ReqInt{Height: nextH})
	if err != nil || hashReply == nil {
		log.Warn("[Init] align: GetBlockHash failed, assuming seq==height", "height", nextH, "err", err)
		return
	}

	// 2. 按 hash 获取 seq
	seqReply, err := p.grpcClient.GetSequenceByHash(ctx, &chain33types.ReqHash{Hash: hashReply.GetHash()})
	if err != nil || seqReply == nil {
		log.Warn("[Init] align: GetSequenceByHash failed, assuming seq==height", "height", nextH, "err", err)
		return
	}

	seq := seqReply.GetData()
	delta := seq - nextH
	// 调整 StartPoint：nextH 对应的 seq，即下一个要处理的 seq
	p.StartPoint = uint64(nextH + delta)
	log.Info("[Init] scan start aligned",
		"lastHeight", lastH,
		"nextHeight", nextH,
		"nextSeq", p.StartPoint,
		"delta_seq_minus_height", delta)
}

// StartWithChain33 从 chain33 gRPC 按 seq 读取区块并处理 evm 交易。
// 替代原来的 StartWithEsClient，不再依赖 sync 程序写入的 ES block.Seq。
func (p *Process) StartWithChain33(grpcClient chain33types.Chain33Client, grpcConn *grpc.ClientConn) {
	p.grpcClient = grpcClient
	p.grpcConn = grpcConn
	if !p.resumeFromSeqMarker() {
		// 没有 marker（首次/老数据）：沿用 height 进度 + alignScanStart 把 height 换成 seq
		p.alignScanStart()
	}

	for {
		// 结束点：fix 模式处理 [StartPoint, EndPoint] 闭区间（EndPoint 含在内），跑完即返回；
		// run 模式保持原语义（到达 end_block 后停住等待，不退出）。
		if p.EndPoint > 0 {
			if p.FixMode && p.StartPoint > uint64(p.EndPoint) {
				log.Info("[Exit] fix mode completed (chain33 mode)",
					"endSeq", p.EndPoint, "processedThrough", p.StartPoint-1)
				return
			}
			if !p.FixMode && p.StartPoint >= uint64(p.EndPoint) {
				p.flushSeqMarkers()
				time.Sleep(time.Second)
				continue
			}
		}

		// 从 chain33 gRPC 按 seq 读取区块
		blockSeq, err := p.getBlockFromChain33(int64(p.StartPoint))
		if err != nil {
			p.flushSeqMarkers()
			log.Warn("Failed to get block from chain33", "err", err, "seq", p.StartPoint)
			time.Sleep(time.Second)
			continue
		}

		// del seq（回滚）：节点通常会把被回滚块的明细带回来（chain33 DelBlock 只删 height→hash，
		// 块体按 hash 仍在），能取到原高度就当场删掉该高度的 events/transactions；取不到就跳过——
		// 不删也无害，后续同高度 add 会先按高度删除再插入（见 parseBlockFromChain33）。
		if blockSeq.Type != schema.SeqTypeAdd {
			h := delBlockHeight(blockSeq)
			if h > 0 && p.EnableDB && p.db != nil {
				if err := p.cleanupRevertedBlock(h); err != nil {
					log.Error("[Reorg] del seq: cleanup block rows failed, will retry",
						"err", err, "seq", blockSeq.SyncSeq, "height", h)
					time.Sleep(time.Second)
					continue
				}
			} else if h > 0 {
				log.Info("[Reorg] del seq, database disabled, skip cleanup",
					"seq", blockSeq.SyncSeq, "height", h)
			} else {
				log.Info("[Reorg] del seq without block height, skip cleanup (同高度 add 会按高度替换)",
					"seq", blockSeq.SyncSeq, "hash", blockSeq.Hash, "type", blockSeq.Type)
			}
			if !p.FixMode && p.EnableDB && p.db != nil {
				if err = p.db.SaveSeqMarker(&database.SeqMarker{
					Seq:    uint64(blockSeq.SyncSeq),
					Height: 0,
					Hash:   blockSeq.Hash,
					Type:   blockSeq.Type,
				}); err != nil {
					log.Error("Failed to save del seq marker, will retry", "err", err, "seq", blockSeq.SyncSeq)
					time.Sleep(time.Second)
					continue
				}
			}
			p.StartPoint = uint64(int64(blockSeq.SyncSeq) + 1)
			continue
		}

		// 整块数据共用一个事务：每块只 1 次 COMMIT，块内的逐笔写入由 database 层
		// 合并成多行 INSERT（见 database/batch.go）；marker/progress 另行每 N 块批量落库。
		var blockTx bool
		if p.inBlockTx() {
			ok, txErr := p.db.BeginBlock()
			if txErr != nil {
				log.Error("Failed to begin block transaction, will retry this seq", "err", txErr, "seq", p.StartPoint)
				time.Sleep(time.Second)
				continue
			}
			blockTx = ok
		}

		err = p.parseBlockFromChain33(blockSeq)
		if err != nil {
			if blockTx {
				p.db.RollbackBlock(blockTx)
			}
			log.Error("Failed to parse block from chain33", "err", err, "seq", p.StartPoint)
			time.Sleep(time.Second)
			continue
		}

		if blockTx {
			if cErr := p.db.CommitBlock(blockTx); cErr != nil {
				log.Error("Failed to commit block transaction, will retry this seq", "err", cErr, "seq", p.StartPoint)
				time.Sleep(time.Second)
				continue
			}
		}

		// 进度：append-only seq marker（权威游标）；同时保留旧的 height 进度便于排查。
		// 每 seqMarkerFlushEvery 块连同 scan_progress 一起批量落库；失败则保留缓冲重试，
		// 不推进游标——重放该 seq（写库路径是幂等的）。
		if p.inBlockTx() {
			var detail chain33types.BlockDetail
			if decErr := chain33types.Decode(blockSeq.BlockDetail, &detail); decErr == nil {
				have := uint64(detail.Block.Height)
				p.appendSeqMarker(
					&database.SeqMarker{
						Seq:    uint64(blockSeq.SyncSeq),
						Height: have,
						Hash:   blockSeq.Hash,
						Type:   blockSeq.Type,
					},
					&database.ScanProgress{
						LastBlockNumber:  have,
						LastBlockHash:    blockSeq.Hash,
						LastBlockTime:    time.Unix(int64(detail.Block.BlockTime), 0),
						ProcessedTxCount: 0,
					},
				)
			}
		}

		// 游标按 seq 递增
		p.StartPoint = uint64(int64(blockSeq.SyncSeq) + 1)
	}
}

// Start 启动模块
func (p *Process) Start() {
	for {
		// 结束点：fix 模式处理 [StartPoint, EndPoint] 闭区间，跑完即返回（不必等链尖）；
		// run 模式保持原语义（到达 end_block 后停住等待，不退出）。
		if p.EndPoint > 0 && p.FixMode && p.StartPoint > uint64(p.EndPoint) {
			log.Info("[Exit] fix mode completed (node mode)",
				"endBlock", p.EndPoint, "processedThrough", p.StartPoint-1)
			return
		}
		if p.EndPoint > 0 && !p.FixMode && p.StartPoint >= uint64(p.EndPoint) {
			time.Sleep(time.Second)
			continue
		}
		blockNum, err := p.cli.BlockNum()
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if blockNum < p.StartPoint {
			time.Sleep(time.Second)
			continue
		}

		block, err := p.cli.BlockByNumber(p.StartPoint)
		if err != nil {
			log.Error("Failed to get block by number", "err", err, "block", p.StartPoint)
			continue
		}
		err = p.ParaseBlock(block)
		if err != nil {
			log.Error("Failed to parse block", "err", err, "block", p.StartPoint)
			continue
		}

		// 更新处理进度
		if !p.FixMode && p.EnableDB && p.db != nil {
			blockTime := time.Unix(int64(block.Time()), 0)
			err = p.db.UpdateScanProgress(
				block.NumberU64(),
				block.Hash().Hex(),
				blockTime,
				0, // processed_tx_count 可以根据需要统计
			)
			if err != nil {
				log.Error("Failed to update scan progress", "err", err, "block", p.StartPoint)
			}
		}

		p.StartPoint++
	}

}

func (p *Process) Close() error {
	// 退出前把缓冲的 marker/progress 落库，避免重启后多重放一段。
	p.flushSeqMarkers()
	if p.cli != nil {
		p.cli.CloseConnect()
	}
	if p.db != nil {
		return p.db.Close()
	}
	return nil
}

// BlockByNumber delegates to Client.BlockByNumber for testing/inspection.
func (p *Process) BlockByNumber(number uint64) (*types.Block, error) {
	return p.cli.BlockByNumber(number)
}

// getBlockFromChain33 从 chain33 gRPC 按 seq 获取区块（同原 ES 中 block.Seq 结构）。
func (p *Process) getBlockFromChain33(seqNum int64) (*block.Seq, error) {
	if p.grpcClient == nil {
		return nil, fmt.Errorf("grpcClient is nil")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	reply, err := p.grpcClient.GetBlockBySeq(ctx, &chain33types.Int64{Data: seqNum})
	if err != nil {
		return nil, fmt.Errorf("GetBlockBySeq seq=%d: %w", seqNum, err)
	}
	if reply == nil {
		return nil, fmt.Errorf("GetBlockBySeq returned nil for seq=%d", seqNum)
	}
	if reply.GetDetail() == nil {
		// 节点没带回明细（异常/空响应）：仍返回 seq/hash/type，让上层写 marker 并推进游标。
		// del seq 拿不到明细时不做清理，交给后续同高度 add 的"按块替换"兜底（见 StartWithChain33）。
		return &block.Seq{
			SyncSeq: int(reply.GetNum()),
			Hash:    fmt.Sprintf("0x%x", reply.GetSeq().GetHash()),
			Type:    int(reply.GetSeq().GetType()),
		}, nil
	}

	seq := &block.Seq{
		SyncSeq:     int(reply.GetNum()),
		Number:      int(reply.GetDetail().Block.GetHeight()),
		Hash:        fmt.Sprintf("0x%x", reply.GetSeq().GetHash()),
		Type:        int(reply.GetSeq().GetType()),
		BlockDetail: chain33types.Encode(reply.GetDetail()),
	}
	return seq, nil
}

// delBlockHeight 从 del seq 的明细里取被回滚块的原高度；取不到（无明细 / Block 为 nil / 高度<=0）返回 0。
// chain33 的 DelBlock 只删 height→hash、块体按 hash 保留，所以 GetBlockBySeq 对 del 通常能带回原块。
func delBlockHeight(blockSeq *block.Seq) uint64 {
	if blockSeq == nil || len(blockSeq.BlockDetail) == 0 {
		return 0
	}
	var detail chain33types.BlockDetail
	if err := chain33types.Decode(blockSeq.BlockDetail, &detail); err != nil {
		return 0
	}
	if detail.Block == nil || detail.Block.Height <= 0 {
		return 0
	}
	return uint64(detail.Block.Height)
}

// cleanupRevertedBlock 按高度删除被回滚块写入的数据（events / transactions），事务内执行；
// 失败返回错误，由调用方不推进游标、稍后重试（删除是幂等的）。
// 注意：token_allowances / token_balances 是当前态、不按高度组织，这里不处理。
func (p *Process) cleanupRevertedBlock(height uint64) error {
	fresh, err := p.db.BeginBlock()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	deletedEvents, deletedTxs, delErr := p.db.DeleteBlockData(height)
	if delErr != nil {
		p.db.RollbackBlock(fresh)
		return fmt.Errorf("delete block data: %w", delErr)
	}
	if cErr := p.db.CommitBlock(fresh); cErr != nil {
		return fmt.Errorf("commit transaction: %w", cErr)
	}
	log.Info("[Reorg] del seq, cleaned block rows",
		"height", height, "deletedEvents", deletedEvents, "deletedTxs", deletedTxs)
	return nil
}

// isEvmExecer 检查执行器是否是evm
func isEvmExecer(execer string) bool {
	return execer == "evm" || strings.HasSuffix(execer, ".evm")
}

// parseBlockFromChain33 解析从 chain33 gRPC 获取的区块（替代原 parseBlockFromChain33）。
func (p *Process) parseBlockFromChain33(blockSeq *block.Seq) (retErr error) {
	if blockSeq == nil {
		return fmt.Errorf("blockSeq is nil")
	}

	// 解码BlockDetail
	var detail chain33types.BlockDetail
	err := chain33types.Decode(blockSeq.BlockDetail, &detail)
	if err != nil {
		return fmt.Errorf("decode BlockDetail failed: %w", err)
	}

	log.Info("[Round] Processing block",
		"seq", blockSeq.SyncSeq,
		"type", blockSeq.Type,
		"height", detail.Block.Height,
		"txCount", len(detail.Block.Txs))

	// 遍历交易，查找evm交易
	evmtxs := make([]int, 0)
	for i, tx := range detail.Block.Txs {
		// 检查执行器是否是evm
		if !isEvmExecer(string(tx.Execer)) {
			continue
		}
		evmtxs = append(evmtxs, i)
	}

	if len(evmtxs) == 0 {
		return nil
	}

	//block := detail.Block
	//var block *types.Block
	block, err := p.cli.BlockByNumber(uint64(detail.Block.Height))
	if err != nil {
		log.Error("Failed to get block by number", "err", err, "height", detail.Block.Height)
		return err
	}
	seqN := len(detail.Block.Txs)
	ethN := block.Transactions().Len()

	var aligned []*types.Transaction
	if ethN < seqN {
		expects, errExpect := buildSlotEthExpectsFromBlockDetail(&detail)
		if errExpect != nil {
			log.Error("Failed to build chain33 slot expects for nonce alignment", "err", errExpect, "height", detail.Block.Height)
			return fmt.Errorf("parseBlockFromChain33 height=%d: eth tx count %d < chain33 %d, nonce alignment: %w",
				detail.Block.Height, ethN, seqN, errExpect)
		}
		aligned, err = blockalign.AlignEthTxsByNonce(block, expects)
		if err != nil {
			log.Error("Failed to align eth txs by nonce", "err", err, "height", detail.Block.Height)
			return fmt.Errorf("parseBlockFromChain33 height=%d: AlignEthTxsByNonce: %w", detail.Block.Height, err)
		}
		log.Info("Aligned eth txs by nonce (eth body count < chain33 seq)",
			"height", detail.Block.Height,
			"chain33TxCount", seqN,
			"ethBlockTxCount", ethN,
		)
	} else if ethN > seqN {
		aligned, err = blockalign.AlignEthTxsWithSeqCount(block, seqN, p.cli)
		if err != nil {
			log.Error("Failed to align eth txs with chain33 block", "err", err, "height", detail.Block.Height)
			return nil
		}
	} else {
		// ethN == seqN: 两边交易数一致，直接使用 block 的交易列表
		aligned = make([]*types.Transaction, ethN)
		for i := 0; i < ethN; i++ {
			aligned[i] = block.Transactions()[i]
		}
	}
	if block.Transactions().Len() != len(detail.Block.Txs) {
		log.Warn("chain33 seq tx count differs from eth_getBlock tx count",
			"seq-seq", blockSeq.SyncSeq,
			"seq-type", blockSeq.Type,
			"seq-hash", blockSeq.Hash,
			"blockHash", block.Hash().Hex(),
			"seq-height", detail.Block.Height,
			"seq-txCount", len(detail.Block.Txs),
			"ethBlockTxCount", block.Transactions().Len(),
		)
	}

	// 幂等替换：处理前先删掉该高度已写入的 events/transactions（重放、reorg 后重扫都走这里）。
	// 放在事务里：删除与后续插入同生共死，避免查询侧看到"块数据空窗"或半截数据。
	if p.EnableDB && p.db != nil {
		fresh, txErr := p.db.BeginBlock()
		if txErr != nil {
			// 起不了事务就不删（宁可留旧数据，也不要在无事务保护下删了写不回去）
			log.Error("Failed to begin block transaction, skip block replacement",
				"err", txErr, "height", detail.Block.Height)
		} else {
			deletedEvents, deletedTxs, delErr := p.db.DeleteBlockData(uint64(detail.Block.Height))
			if delErr != nil {
				p.db.RollbackBlock(fresh)
				return fmt.Errorf("replace block height=%d: %w", detail.Block.Height, delErr)
			}
			if deletedEvents > 0 || deletedTxs > 0 {
				log.Info("Replaced existing block rows (replay/reorg)",
					"height", detail.Block.Height, "deletedEvents", deletedEvents, "deletedTxs", deletedTxs)
			}
			defer func() {
				if retErr != nil {
					p.db.RollbackBlock(fresh)
					return
				}
				if cErr := p.db.CommitBlock(fresh); cErr != nil {
					log.Error("Failed to commit block transaction", "err", cErr, "height", detail.Block.Height)
				}
			}()
		}
	}

	log.Debug("Processing block transactions",
		"startPoint", p.StartPoint,
		"height", detail.Block.Height,
		"txCount", len(aligned))
	for _, idx := range evmtxs {
		if idx < 0 || idx >= len(aligned) {
			log.Warn("parseBlockFromChain33: EVM tx index out of range, skip",
				"height", detail.Block.Height,
				"evmTxIndex", idx,
				"alignedLen", len(aligned))
			continue
		}
		if aligned[idx] == nil {
			var c33TxHash string
			if idx < len(detail.Block.Txs) {
				c33TxHash = hexutil.Encode(detail.Block.Txs[idx].Hash())
			}
			log.Warn("parseBlockFromChain33: missing ethereum tx body for EVM slot, skip",
				"height", detail.Block.Height,
				"evmTxIndex", idx,
				"chain33TxHash", c33TxHash)
			continue
		}
		tx := aligned[idx]
		err := p.processTransactionWithReceipt(tx, block)
		if err != nil {
			// 处理失败只打日志，不返回错误，避免上层对同一块反复重试形成死循环
			var c33TxHash string
			if idx < len(detail.Block.Txs) {
				c33TxHash = hexutil.Encode(detail.Block.Txs[idx].Hash())
			}
			log.Warn("Failed to process transaction (chain33 mode), may be chain33 tx",
				"err", err,
				"height", detail.Block.Height,
				"blockHash", block.Hash().Hex(),
				"evmTxIndex", idx,
				"ethTxHash", tx.Hash().Hex(),
				"ethTxNonce", tx.Nonce(),
				"ethTxTo", func() string {
					if tx.To() != nil {
						return tx.To().Hex()
					}
					return "<contract_create>"
				}(),
				"chain33TxHash", c33TxHash,
			)
		}
	}

	return nil
}

// handleContractCreation 处理合约创建
func (p *Process) handleContractCreation(tx *types.Transaction, receipt *types.Receipt, block *types.Block) error {
	if receipt == nil || receipt.ContractAddress == (common.Address{}) {
		return fmt.Errorf("invalid receipt or contract address")
	}

	// 如果合约已在 DB 中且部署信息完整，跳过重复检测
	if p.EnableDB && p.db != nil {
		existing, dbErr := p.db.GetContractByAddress(normalizeAddress(receipt.ContractAddress.Hex()))
		if dbErr == nil && existing != nil && existing.DeployTxHash != "" {
			log.Debug("Contract already in DB with deploy info, skipping re-check",
				"contract", receipt.ContractAddress.Hex())
			return nil
		}
	}

	// 检查是否为ERC20合约
	isERC20, err := p.checkERC20BySelector(&receipt.ContractAddress)
	if err != nil {
		log.Warn("Failed to check ERC20 selector, saving as UNKNOWN contract",
			"err", err,
			"contract", receipt.ContractAddress.Hex())
		// 检查失败，保存为UNKNOWN类型
		return p.saveNonERC20ContractToDB(receipt, block, tx, "UNKNOWN")
	}

	if !isERC20 {
		// 不是ERC20合约，保存为UNKNOWN类型
		log.Info("Contract is not ERC20, saving as UNKNOWN",
			"contract", receipt.ContractAddress.Hex())
		return p.saveNonERC20ContractToDB(receipt, block, tx, "UNKNOWN")
	}

	// 是ERC20合约，获取合约信息
	decimals, err := p.unPackageAbi("decimals", &receipt.ContractAddress)
	if err != nil {
		return err
	}
	cname, err := p.unPackageAbi("name", &receipt.ContractAddress)
	if err != nil {
		return err
	}
	symbol, err := p.unPackageAbi("symbol", &receipt.ContractAddress)
	if err != nil {
		return err
	}
	supply, err := p.unPackageAbi("totalSupply", &receipt.ContractAddress)
	if err != nil {
		return err
	}

	ut := time.Unix(int64(block.Time()), 0)
	cst := tz.CST()

	// 使用 Debug 级别输出详细的合约信息
	log.Debug("Contract creation details",
		"address", receipt.ContractAddress.Hex(),
		"name", fmt.Sprintf("%v", cname),
		"symbol", fmt.Sprintf("%v", symbol),
		"totalSupply", fmt.Sprintf("%v", supply),
		"decimals", fmt.Sprintf("%v", decimals),
		"deployTime", ut.In(cst).Format("2006-01-02 15:04:05"),
		"block", block.NumberU64())

	// 写入数据库
	if p.EnableDB {
		err = p.saveContractToDB(receipt, block, tx, cname, symbol, decimals, supply)
		if err != nil {
			log.Error("Failed to save contract to database",
				"err", err,
				"contract", receipt.ContractAddress.Hex())
		} else {
			log.Info("Contract saved to database",
				"contract", receipt.ContractAddress.Hex(),
				"name", fmt.Sprintf("%v", cname),
				"symbol", fmt.Sprintf("%v", symbol))
		}
	}

	return nil
}

// ParaseBlock 解析区块
func (p *Process) ParaseBlock(block *types.Block) error {

	if block == nil {
		time.Sleep(time.Second)
		return fmt.Errorf("nil block")
	}

	txs := block.Transactions()

	log.Debug("Processing block transactions",
		"startPoint", p.StartPoint,
		"height", block.NumberU64(),
		"txCount", len(txs))
	for _, tx := range txs {
		if tx == nil {
			log.Warn("Skipping nil transaction slot (node omitted tx body)",
				"block", block.NumberU64())
			continue
		}
		err := p.processTransactionWithReceipt(tx, block)
		if err != nil {
			// 处理失败不影响其他交易的处理
			log.Warn("Failed to process transaction (node mode), may be chain33 tx",
				"err", err,
				"height", block.NumberU64(),
				"blockHash", block.Hash().Hex(),
				"ethTxHash", tx.Hash().Hex(),
				"ethTxNonce", tx.Nonce(),
				"ethTxTo", func() string {
					if tx.To() != nil {
						return tx.To().Hex()
					}
					return "<contract_create>"
				}(),
			)
		}
	}
	return nil
}

// processTransactionWithReceipt 获取receipt并处理交易。
// 重构后 saveTransactionToDB 作为统一出口，所有交易（含 ETH 转账、非 ERC20 调用）均写入。
func (p *Process) processTransactionWithReceipt(tx *types.Transaction, block *types.Block) error {
	receipt, err := p.cli.TxReceipt(tx.Hash())
	if err != nil {
		return fmt.Errorf("failed to get transaction receipt: %w", err)
	}
	if receipt == nil {
		return fmt.Errorf("receipt is nil for tx: %s", tx.Hash().Hex())
	}

	// 确定交易分类信息，用于外层统一保存
	contractAddr, funcSelector, funcName := classifyTxForSave(tx, receipt)

	// 确保合约在 contracts 表中有对应行（FK 约束）
	if p.EnableDB && p.db != nil && contractAddr != (common.Address{}) {
		if err := p.db.EnsureContract(normalizeAddress(contractAddr.Hex())); err != nil {
			log.Warn("Failed to ensure contract in DB",
				"err", err, "contract", contractAddr.Hex())
		}
	}

	// 统一保存交易记录
	if p.EnableDB && contractAddr != (common.Address{}) {
		if err := p.saveTransactionToDB(tx, receipt, block, contractAddr, funcSelector, funcName); err != nil {
			log.Error("Failed to save transaction", "err", err, "txHash", tx.Hash().Hex())
		}
	}

	// 失败交易跳过后续事件解析
	if receipt.Status != types.ReceiptStatusSuccessful {
		log.Info("Transaction reverted, skipping event parsing",
			"txHash", tx.Hash().Hex(), "height", block.NumberU64())
		return nil
	}

	// 根据交易类型做专项处理
	if tx.To() == nil {
		return p.handleContractCreation(tx, receipt, block)
	}
	return p.parseERC20Transfer(tx, receipt, block)
}

// classifyTxForSave 根据交易类型确定保存到 transactions 表的基本字段。
func classifyTxForSave(tx *types.Transaction, receipt *types.Receipt) (contractAddr common.Address, funcSelector, funcName string) {
	txData := tx.Data()

	if tx.To() == nil {
		// 合约创建
		contractAddr = receipt.ContractAddress
		if len(txData) >= 4 {
			funcSelector = hex.EncodeToString(txData[:4])
		} else {
			funcSelector = "0x"
		}
		funcName = "contract_creation"
	} else if len(txData) == 0 {
		// 普通 ETH/BTY 转账：统一指向主币转账哨兵地址（database.NativeTransferAddress）。
		// 否则每个收款 EOA 都会在 contracts 里留一条 UNKNOWN 占位行，表会无限增长。
		contractAddr = common.HexToAddress(database.NativeTransferAddress)
		funcSelector = "0x"
		funcName = "eth_transfer"
	} else if len(txData) >= 4 {
		// 合约调用
		contractAddr = *tx.To()
		funcSelector = hex.EncodeToString(txData[:4])
		funcName = "unknown"
	} else {
		// 短 data，按 ETH 转账处理，同样指向主币转账哨兵地址
		contractAddr = common.HexToAddress(database.NativeTransferAddress)
		funcSelector = "0x"
		funcName = "unknown"
	}
	return
}

func (p *Process) unPackageAbi(methodName string, cAddress *common.Address) (interface{}, error) {
	parsedAbi, err := abi.JSON(strings.NewReader(generated.ERC20ABI))
	if err != nil {
		panic(err)
	}
	abidata, err := parsedAbi.Pack(methodName)
	if err != nil {
		return nil, err
	}
	//通过节点查询返回evm查询结果
	var calldata ethereum.CallMsg
	calldata.Data = abidata
	calldata.To = cAddress
	callResult, err := p.cli.CallContract(calldata, nil)
	if err != nil {
		return nil, err
	}
	var result interface{}
	err = parsedAbi.UnpackIntoInterface(&result, methodName, callResult)
	if err != nil {
		return nil, err
	}

	return result, nil

}

// unPackageAbiWithArgs 带参数的ABI调用
func (p *Process) unPackageAbiWithArgs(methodName string, cAddress *common.Address, args ...interface{}) (interface{}, error) {
	parsedAbi, err := abi.JSON(strings.NewReader(generated.ERC20ABI))
	if err != nil {
		panic(err)
	}
	abidata, err := parsedAbi.Pack(methodName, args...)
	if err != nil {
		return nil, err
	}
	//通过节点查询返回evm查询结果
	var calldata ethereum.CallMsg
	calldata.Data = abidata
	calldata.To = cAddress
	callResult, err := p.cli.CallContract(calldata, nil)
	if err != nil {
		return nil, err
	}
	var result interface{}
	err = parsedAbi.UnpackIntoInterface(&result, methodName, callResult)
	if err != nil {
		return nil, err
	}

	return result, nil
}

// checkERC20BySelector 通过检查函数选择器验证合约是否为ERC20合约。
// 结果会缓存到进程级 contractCache，避免对同一地址重复发起 eth_getCode。
func (p *Process) checkERC20BySelector(contractAddress *common.Address) (bool, error) {
	// 检查缓存
	entry, ok := p.contractCache[*contractAddress]
	if ok && entry.checked {
		return entry.isERC20, nil
	}

	// 确保有缓存条目
	if !ok {
		entry = &contractCacheEntry{}
		p.contractCache[*contractAddress] = entry
	}

	isERC20, err := p.checkERC20BySelectorUncached(contractAddress)

	// 缓存结果（包括非 ERC20 和失败的结果）
	entry.checked = true
	entry.isERC20 = isERC20

	return isERC20, err
}

// checkERC20BySelectorUncached 无缓存的字节码选择器检测。
func (p *Process) checkERC20BySelectorUncached(contractAddress *common.Address) (bool, error) {
	// 获取合约字节码
	code, err := p.cli.CodeAt(*contractAddress, nil)
	if err != nil {
		return false, fmt.Errorf("failed to get contract code: %w", err)
	}

	// 如果合约代码为空，不是合约地址
	if len(code) == 0 {
		return false, nil
	}

	// 将字节码转换为十六进制字符串以便搜索
	codeHex := hex.EncodeToString(code)

	requiredCoreSelectors := []string{
		"18160ddd", // totalSupply()
		"70a08231", // balanceOf(address)
		"a9059cbb", // transfer(address,uint256)
		"23b872dd", // transferFrom(address,address,uint256)
		"095ea7b3", // approve(address,uint256)
		"dd62ed3e", // allowance(address,address)
	}

	optionalSelectors := []string{
		"06fdde03", // name()
		"95d89b41", // symbol()
		"313ce567", // decimals()
	}

	extensionSelectors := []string{
		"39509351", // increaseAllowance(address,uint256)
		"a457c2d7", // decreaseAllowance(address,uint256)
	}

	// 使用 "63" + selector 匹配 PUSH4 指令，EVM 中 PUSH4 操作码为 0x63。
	// 仅匹配裸 4 字节 selector 会将字节码中碰巧出现的常量数据误判为函数选择器。
	coreFoundCount := 0
	for _, selector := range requiredCoreSelectors {
		if strings.Contains(codeHex, "63"+selector) {
			coreFoundCount++
		}
	}

	optionalFoundCount := 0
	for _, selector := range optionalSelectors {
		if strings.Contains(codeHex, "63"+selector) {
			optionalFoundCount++
		}
	}

	extensionFoundCount := 0
	for _, selector := range extensionSelectors {
		if strings.Contains(codeHex, "63"+selector) {
			extensionFoundCount++
		}
	}

	if coreFoundCount >= 4 {
		_, err := p.unPackageAbi("totalSupply", contractAddress)
		if err != nil {
			return false, fmt.Errorf("totalSupply call failed: %w", err)
		}

		zeroAddr := common.HexToAddress("0x0000000000000000000000000000000000000000")
		_, _ = p.unPackageAbiWithArgs("balanceOf", contractAddress, zeroAddr)

		log.Debug("ERC20 validation result",
			"core", fmt.Sprintf("%d/%d", coreFoundCount, len(requiredCoreSelectors)),
			"optional", fmt.Sprintf("%d/%d", optionalFoundCount, len(optionalSelectors)),
			"extension", fmt.Sprintf("%d/%d", extensionFoundCount, len(extensionSelectors)),
			"contract", contractAddress.Hex())

		return true, nil
	}

	return false, fmt.Errorf("insufficient ERC20 core functions found: %d/%d required", coreFoundCount, len(requiredCoreSelectors))
}

// parseERC20Transfer 解析ERC20 token transfer交易
func (p *Process) parseERC20Transfer(tx *types.Transaction, receipt *types.Receipt, block *types.Block) error {
	// 检查交易输入数据，判断是否是ERC20调用
	txData := tx.Data()
	if len(txData) < 4 {
		// 不是合约调用，可能是普通ETH转账
		return nil
	}

	// 使用共享解析器解析 Transfer 和 Approval 事件
	rawTransfers, rawApprovals, err := txparser.ParseReceiptLogs(receipt.Logs)
	if err != nil {
		return fmt.Errorf("failed to parse receipt logs: %w", err)
	}

	type TransferWithLogIndex struct {
		TransferInfo
		LogIndex uint
	}
	var transfers []TransferWithLogIndex
	for _, rt := range rawTransfers {
		tokenInfo, err := p.getTokenInfo(&rt.TokenAddress)
		if err != nil {
			tokenInfo = &TokenInfo{
				Address:  rt.TokenAddress.Hex(),
				Symbol:   "UNKNOWN",
				Decimals: 18,
				Name:     "Unknown Token",
			}
		}
		transfers = append(transfers, TransferWithLogIndex{
			TransferInfo: TransferInfo{
				TokenAddress: rt.TokenAddress,
				From:         rt.From,
				To:           rt.To,
				Value:        rt.Value,
				TokenInfo:    *tokenInfo,
			},
			LogIndex: rt.LogIndex,
		})
	}
	approvals := rawApprovals

	// 如果没有找到Transfer事件，可能不是ERC20转账
	if len(transfers) == 0 {
		return nil
	}

	// 输出详细的transfer信息
	ut := time.Unix(int64(block.Time()), 0)
	cst := tz.CST()

	// 尝试从交易签名中恢复发送者地址
	var fromAddr common.Address
	if tx.ChainId() != nil {
		signer := types.NewEIP155Signer(tx.ChainId())
		if sender, err := types.Sender(signer, tx); err == nil {
			fromAddr = sender
		}
	}

	// 使用 Debug 级别输出详细的交易信息
	log.Debug("Processing ERC20 transfer transaction",
		"txHash", tx.Hash().Hex(),
		"block", block.NumberU64(),
		"blockTime", ut.In(cst).Format("2006-01-02 15:04:05"),
		"from", func() string {
			if fromAddr != (common.Address{}) {
				return fromAddr.Hex()
			}
			return ""
		}(),
		"to", func() string {
			if tx.To() != nil {
				return tx.To().Hex()
			}
			return ""
		}(),
		"gasUsed", receipt.GasUsed,
		"transferCount", len(transfers))

	// 输出每个Transfer事件的详细信息
	for i, transfer := range transfers {
		// 计算实际金额（考虑decimals）
		decimals := big.NewInt(int64(transfer.TokenInfo.Decimals))
		divisor := new(big.Int).Exp(big.NewInt(10), decimals, nil)
		actualValue := new(big.Float).Quo(new(big.Float).SetInt(transfer.Value), new(big.Float).SetInt(divisor))

		log.Debug("Transfer event",
			"index", i+1,
			"tokenAddress", transfer.TokenAddress.Hex(),
			"tokenName", transfer.TokenInfo.Name,
			"tokenSymbol", transfer.TokenInfo.Symbol,
			"tokenDecimals", transfer.TokenInfo.Decimals,
			"from", transfer.From.Hex(),
			"to", transfer.To.Hex(),
			"valueRaw", transfer.Value.String(),
			"valueFormatted", actualValue.Text('f', int(transfer.TokenInfo.Decimals))+" "+transfer.TokenInfo.Symbol)
	}

	// 写入数据库
	if p.EnableDB {
		// 收集所有不同的ERC20合约地址
		contractAddresses := make(map[common.Address]bool)
		for _, transfer := range transfers {
			contractAddresses[transfer.TokenAddress] = true
		}

		// 为每个不同的ERC20合约分别处理
		for contractAddress := range contractAddresses {
			// 检查合约是否已经记录到数据库, 如果没有需要通过合约地址查询合约信息并检查是否为erc20合约
			// 如果是erc20合约, 需要在数据库中记录合约信息
			// 规范化地址为小写，确保大小写不敏感查询
			_, err := p.db.GetContractByAddress(normalizeAddress(contractAddress.Hex()))
			if err != nil {
				// 合约不在数据库中，需要查询并保存
				log.Info("Contract not found in database, querying contract info", "contract", contractAddress.Hex())

				// 验证是否为ERC20合约
				isERC20, err := p.checkERC20BySelector(&contractAddress)
				if err != nil {
					log.Warn("Failed to verify ERC20 contract, saving as UNKNOWN",
						"err", err,
						"contract", contractAddress.Hex())
					// 验证失败，保存为UNKNOWN类型
					err = p.saveNonERC20ContractInfoFromAddress(&contractAddress, block, "UNKNOWN")
					if err != nil {
						log.Error("Failed to save non-ERC20 contract info",
							"err", err,
							"contract", contractAddress.Hex())
					} else {
						log.Info("Non-ERC20 contract saved to database", "contract", contractAddress.Hex())
					}
					// 继续处理transfer事件
					continue
				} else if !isERC20 {
					log.Info("Contract is not ERC20, but has Transfer event, saving as UNKNOWN",
						"contract", contractAddress.Hex())
					// 虽然不是ERC20，但既然有Transfer事件，保存为UNKNOWN类型
					err = p.saveNonERC20ContractInfoFromAddress(&contractAddress, block, "UNKNOWN")
					if err != nil {
						log.Error("Failed to save non-ERC20 contract info",
							"err", err,
							"contract", contractAddress.Hex())
					} else {
						log.Info("Non-ERC20 contract saved to database", "contract", contractAddress.Hex())
					}
					// 继续处理transfer事件
					continue
				} else {
					// 是ERC20合约，获取合约信息并保存
					log.Info("Contract is ERC20, fetching contract info", "contract", contractAddress.Hex())
					err = p.saveContractInfoFromAddress(&contractAddress, block)
					if err != nil {
						log.Error("Failed to save contract info",
							"err", err,
							"contract", contractAddress.Hex())
						// 即使保存失败，也继续处理transfer事件
					} else {
						log.Info("Contract info saved to database", "contract", contractAddress.Hex())
					}
				}
			} else {
				log.Debug("Contract already exists in database", "contract", contractAddress.Hex())
			}
		}

		// 保存每个Transfer事件并更新余额
		for _, transfer := range transfers {
			// 过滤零地址 token
			if transfer.TokenAddress == (common.Address{}) {
				log.Warn("Skipping Transfer event with zero token address",
					"txHash", tx.Hash().Hex(),
					"from", transfer.From.Hex(),
					"to", transfer.To.Hex())
				continue
			}
			// 保存事件（使用实际的log index）
			err := p.saveEventToDB(&transfer.TransferInfo, block, tx.Hash(), transfer.LogIndex)
			if err != nil {
				log.Error("Failed to save event to database",
					"err", err,
					"txHash", tx.Hash().Hex(),
					"logIndex", transfer.LogIndex,
					"block", block.NumberU64())
			} else {
				log.Debug("Event saved to database",
					"txHash", tx.Hash().Hex(),
					"logIndex", transfer.LogIndex,
					"from", transfer.From.Hex(),
					"to", transfer.To.Hex(),
					"value", transfer.Value.String(),
					"token", transfer.TokenAddress.Hex())
			}

			if p.SkipInlineBalanceUpdate {
				if err := p.touchBalanceRowInDB(transfer.From, transfer.TokenAddress, tx.Hash(), block.NumberU64()); err != nil {
					log.Error("Failed to touch from balance row",
						"err", err,
						"address", transfer.From.Hex(),
						"token", transfer.TokenAddress.Hex())
				}
				if err := p.touchBalanceRowInDB(transfer.To, transfer.TokenAddress, tx.Hash(), block.NumberU64()); err != nil {
					log.Error("Failed to touch to balance row",
						"err", err,
						"address", transfer.To.Hex(),
						"token", transfer.TokenAddress.Hex())
				}
			} else {
				// 更新发送者余额（减少）
				fromBalance, err := p.getBalanceFromContract(&transfer.TokenAddress, &transfer.From)
				if err == nil {
					err = p.updateBalanceInDB(transfer.From, transfer.TokenAddress, fromBalance, tx.Hash(), block.NumberU64())
					if err != nil {
						log.Error("Failed to update from balance",
							"err", err,
							"address", transfer.From.Hex(),
							"token", transfer.TokenAddress.Hex())
					}
				}

				// 更新接收者余额（增加）
				toBalance, err := p.getBalanceFromContract(&transfer.TokenAddress, &transfer.To)
				if err == nil {
					err = p.updateBalanceInDB(transfer.To, transfer.TokenAddress, toBalance, tx.Hash(), block.NumberU64())
					if err != nil {
						log.Error("Failed to update to balance",
							"err", err,
							"address", transfer.To.Hex(),
							"token", transfer.TokenAddress.Hex())
					}
				}
			}
		}
	}

	// 处理 Approval 事件：保存到 events 表和 token_allowances 表
	if p.EnableDB {
		for _, approval := range approvals {
			// 过滤零地址 token（chain33 系统合约或异常事件）
			if approval.TokenAddress == (common.Address{}) {
				log.Warn("Skipping Approval event with zero token address",
					"txHash", tx.Hash().Hex(),
					"owner", approval.Owner.Hex(),
					"spender", approval.Spender.Hex())
				continue
			}
			// 保存 Approval 事件
			err := p.saveApprovalEventToDB(&approval, block, tx.Hash())
			if err != nil {
				log.Error("Failed to save approval event",
					"err", err,
					"txHash", tx.Hash().Hex(),
					"owner", approval.Owner.Hex(),
					"spender", approval.Spender.Hex(),
					"token", approval.TokenAddress.Hex())
			}

			// 更新 token_allowances
			err = p.updateAllowanceInDB(
				approval.Owner,
				approval.Spender,
				approval.TokenAddress,
				approval.Value,
				tx.Hash(),
				block.NumberU64(),
			)
			if err != nil {
				log.Error("Failed to update allowance",
					"err", err,
					"owner", approval.Owner.Hex(),
					"spender", approval.Spender.Hex(),
					"token", approval.TokenAddress.Hex())
			} else {
				log.Debug("Allowance updated",
					"owner", approval.Owner.Hex(),
					"spender", approval.Spender.Hex(),
					"token", approval.TokenAddress.Hex(),
					"amount", approval.Value.String())
			}
		}
	}

	return nil
}

// saveApprovalEventToDB 保存 Approval 事件到 events 表
func (p *Process) saveApprovalEventToDB(approval *txparser.ParsedApproval, block *types.Block, txHash common.Hash) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// Approval事件的topic0签名
	approvalEventSig := common.HexToHash("0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925")

	dbEvent := &database.Event{
		TxHash:          txHash.Hex(),
		BlockNumber:     block.NumberU64(),
		BlockTime:       time.Unix(int64(block.Time()), 0),
		LogIndex:        approval.LogIndex,
		ContractAddress: normalizeAddress(approval.TokenAddress.Hex()),
		EventName:       "Approval",
		EventSignature:  approvalEventSig.Hex(),
		OwnerAddress:    normalizeAddress(approval.Owner.Hex()),
		SpenderAddress:  normalizeAddress(approval.Spender.Hex()),
		Amount:          normalizeApprovalAmount(approval.Value),
		Topic0:          approvalEventSig.Hex(),
		Topic1:          common.BytesToHash(approval.Owner.Bytes()).Hex(),
		Topic2:          common.BytesToHash(approval.Spender.Bytes()).Hex(),
	}

	return p.db.SaveEvent(dbEvent)
}

// updateAllowanceInDB 更新授权额度到 token_allowances 表
// amount=0 时删除记录（授权已撤销）
func (p *Process) updateAllowanceInDB(owner, spender, contractAddress common.Address, amount *big.Int, txHash common.Hash, blockNumber uint64) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	zero := big.NewInt(0)
	if amount.Cmp(zero) == 0 {
		// amount=0 表示取消授权，删除记录
		return p.db.DeleteAllowance(
			normalizeAddress(owner.Hex()),
			normalizeAddress(spender.Hex()),
			normalizeAddress(contractAddress.Hex()),
		)
	}

	return p.db.UpsertAllowance(
		normalizeAddress(owner.Hex()),
		normalizeAddress(spender.Hex()),
		normalizeAddress(contractAddress.Hex()),
		normalizeApprovalAmount(amount),
		txHash.Hex(),
		blockNumber,
	)
}

// getBalanceFromContract 从合约获取地址余额
func (p *Process) getBalanceFromContract(contractAddress, address *common.Address) (*big.Int, error) {
	result, err := p.unPackageAbiWithArgs("balanceOf", contractAddress, *address)
	if err != nil {
		return nil, err
	}

	var balance *big.Int
	switch v := result.(type) {
	case *big.Int:
		balance = v
	case []interface{}:
		if len(v) > 0 {
			if b, ok := v[0].(*big.Int); ok {
				balance = b
			}
		}
	}

	if balance == nil {
		return big.NewInt(0), nil
	}
	return balance, nil
}

// TransferInfo 转账信息
type TransferInfo struct {
	TokenAddress common.Address
	From         common.Address
	To           common.Address
	Value        *big.Int
	TokenInfo    TokenInfo
}

// TokenInfo 代币信息
type TokenInfo struct {
	Address  string
	Name     string
	Symbol   string
	Decimals uint8
}

// getTokenInfo 获取代币信息，进程级缓存避免对同一地址重复发起 eth_call。
func (p *Process) getTokenInfo(tokenAddress *common.Address) (*TokenInfo, error) {
	entry, ok := p.contractCache[*tokenAddress]
	if ok && entry.info != nil {
		return entry.info, nil
	}

	info := &TokenInfo{
		Address: tokenAddress.Hex(),
	}

	// 获取代币名称
	name, err := p.unPackageAbi("name", tokenAddress)
	if err == nil {
		info.Name = fmt.Sprintf("%v", name)
	}

	// 获取代币符号
	symbol, err := p.unPackageAbi("symbol", tokenAddress)
	if err == nil {
		info.Symbol = fmt.Sprintf("%v", symbol)
	}

	// 获取小数位数
	decimals, err := p.unPackageAbi("decimals", tokenAddress)
	if err == nil {
		switch v := decimals.(type) {
		case uint8:
			info.Decimals = v
		case uint64:
			info.Decimals = uint8(v)
		case *big.Int:
			info.Decimals = uint8(v.Uint64())
		default:
			info.Decimals = 18
		}
	} else {
		info.Decimals = 18
	}

	// 写入缓存
	if !ok {
		p.contractCache[*tokenAddress] = &contractCacheEntry{}
	}
	p.contractCache[*tokenAddress].info = info

	return info, nil
}

// saveContractToDB 保存合约信息到数据库
func (p *Process) saveContractToDB(receipt *types.Receipt, block *types.Block, tx *types.Transaction, name, symbol interface{}, decimals, supply interface{}) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// 转换数据类型
	var decimalsVal uint8 = 18
	if decimals != nil {
		switch v := decimals.(type) {
		case uint8:
			decimalsVal = v
		case uint64:
			decimalsVal = uint8(v)
		case *big.Int:
			decimalsVal = uint8(v.Uint64())
		}
	}

	var totalSupply *big.Int
	if supply != nil {
		switch v := supply.(type) {
		case *big.Int:
			totalSupply = v
		case uint64:
			totalSupply = big.NewInt(int64(v))
		}
	}

	// 获取已验证的函数选择器列表
	verifiedFuncs := []string{"18160ddd", "70a08231", "a9059cbb", "23b872dd", "095ea7b3", "dd62ed3e"}
	verifiedFuncsJSON, _ := json.Marshal(verifiedFuncs)

	// 尝试获取发送者地址
	var deployerAddr string
	if tx.ChainId() != nil {
		signer := types.NewEIP155Signer(tx.ChainId())
		if sender, err := types.Sender(signer, tx); err == nil {
			deployerAddr = sender.Hex()
		}
	}

	contract := &database.Contract{
		ContractAddress:    normalizeAddress(receipt.ContractAddress.Hex()),
		ContractName:       fmt.Sprintf("%v", name),
		ContractSymbol:     fmt.Sprintf("%v", symbol),
		ContractType:       "ERC20",
		Decimals:           decimalsVal,
		TotalSupply:        totalSupply,
		DeployTxHash:       tx.Hash().Hex(),
		DeployBlockNumber:  block.NumberU64(),
		DeployBlockTime:    time.Unix(int64(block.Time()), 0),
		DeployerAddress:    normalizeAddress(deployerAddr),
		VerificationStatus: 1,
		VerifiedFunctions:  string(verifiedFuncsJSON),
	}

	return p.db.SaveContract(contract)
}

// saveContractInfoFromAddress 从合约地址获取合约信息并保存到数据库
// 用于处理已存在的合约（非部署交易中发现）。
// 优先使用进程级缓存（getTokenInfo 已缓存 name/symbol/decimals），
// 缓存未命中时才发起 eth_call。
func (p *Process) saveContractInfoFromAddress(contractAddress *common.Address, block *types.Block) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// 尝试从缓存获取 token info（parseERC20Transfer 中 getTokenInfo 已填充）
	var cname, symbol, decimals interface{}
	var err error
	cached, ok := p.contractCache[*contractAddress]
	if ok && cached.info != nil {
		cname = cached.info.Name
		symbol = cached.info.Symbol
		decimals = cached.info.Decimals
	} else {
		cname, err = p.unPackageAbi("name", contractAddress)
		if err != nil {
			log.Warn("Failed to get contract name, using default", "err", err, "contract", contractAddress.Hex())
			cname = "Unknown"
		}
		symbol, err = p.unPackageAbi("symbol", contractAddress)
		if err != nil {
			log.Warn("Failed to get contract symbol, using default", "err", err, "contract", contractAddress.Hex())
			symbol = "UNKNOWN"
		}
		decimals, err = p.unPackageAbi("decimals", contractAddress)
		if err != nil {
			log.Warn("Failed to get contract decimals, using default", "err", err, "contract", contractAddress.Hex())
			decimals = uint8(18)
		}
	}

	supply, err := p.unPackageAbi("totalSupply", contractAddress)
	if err != nil {
		log.Warn("Failed to get contract totalSupply, using default",
			"err", err,
			"contract", contractAddress.Hex())
		supply = big.NewInt(0)
	}

	// 转换数据类型
	var decimalsVal uint8 = 18
	if decimals != nil {
		switch v := decimals.(type) {
		case uint8:
			decimalsVal = v
		case uint64:
			decimalsVal = uint8(v)
		case *big.Int:
			decimalsVal = uint8(v.Uint64())
		}
	}

	var totalSupply *big.Int
	if supply != nil {
		switch v := supply.(type) {
		case *big.Int:
			totalSupply = v
		case uint64:
			totalSupply = big.NewInt(int64(v))
		}
	} else {
		totalSupply = big.NewInt(0)
	}

	// 获取已验证的函数选择器列表
	verifiedFuncs := []string{"18160ddd", "70a08231", "a9059cbb", "23b872dd", "095ea7b3", "dd62ed3e"}
	verifiedFuncsJSON, _ := json.Marshal(verifiedFuncs)

	// 对于已存在的合约，我们没有部署交易信息，使用默认值
	contract := &database.Contract{
		ContractAddress:    normalizeAddress(contractAddress.Hex()),
		ContractName:       fmt.Sprintf("%v", cname),
		ContractSymbol:     fmt.Sprintf("%v", symbol),
		ContractType:       "ERC20",
		Decimals:           decimalsVal,
		TotalSupply:        totalSupply,
		DeployTxHash:       "",                                // 未知，因为不是从部署交易中发现的
		DeployBlockNumber:  0,                                 // 未知
		DeployBlockTime:    time.Unix(int64(block.Time()), 0), // 使用当前区块时间作为参考
		DeployerAddress:    "",                                // 未知
		VerificationStatus: 1,
		VerifiedFunctions:  string(verifiedFuncsJSON),
	}

	return p.db.SaveContract(contract)
}

// saveNonERC20ContractToDB 保存非ERC20合约信息到数据库（从部署交易）
func (p *Process) saveNonERC20ContractToDB(receipt *types.Receipt, block *types.Block, tx *types.Transaction, contractType string) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// 尝试获取发送者地址
	var deployerAddr string
	if tx.ChainId() != nil {
		signer := types.NewEIP155Signer(tx.ChainId())
		if sender, err := types.Sender(signer, tx); err == nil {
			deployerAddr = sender.Hex()
		}
	}

	contract := &database.Contract{
		ContractAddress:    normalizeAddress(receipt.ContractAddress.Hex()),
		ContractName:       "Unknown",
		ContractSymbol:     "UNKNOWN",
		ContractType:       contractType,
		Decimals:           0, // 非ERC20合约没有decimals
		TotalSupply:        big.NewInt(0),
		DeployTxHash:       tx.Hash().Hex(),
		DeployBlockNumber:  block.NumberU64(),
		DeployBlockTime:    time.Unix(int64(block.Time()), 0),
		DeployerAddress:    normalizeAddress(deployerAddr),
		VerificationStatus: 0,    // 未验证
		VerifiedFunctions:  "[]", // 空数组
	}

	return p.db.SaveContract(contract)
}

// saveNonERC20ContractInfoFromAddress 保存非ERC20合约信息到数据库（从地址查询）
func (p *Process) saveNonERC20ContractInfoFromAddress(contractAddress *common.Address, block *types.Block, contractType string) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	contract := &database.Contract{
		ContractAddress:    normalizeAddress(contractAddress.Hex()),
		ContractName:       "Unknown",
		ContractSymbol:     "UNKNOWN",
		ContractType:       contractType,
		Decimals:           0, // 非ERC20合约没有decimals
		TotalSupply:        big.NewInt(0),
		DeployTxHash:       "",                                // 未知，因为不是从部署交易中发现的
		DeployBlockNumber:  0,                                 // 未知
		DeployBlockTime:    time.Unix(int64(block.Time()), 0), // 使用当前区块时间作为参考
		DeployerAddress:    "",                                // 未知
		VerificationStatus: 0,                                 // 未验证
		VerifiedFunctions:  "[]",                              // 空数组
	}

	return p.db.SaveContract(contract)
}

// saveTransactionToDB 保存交易信息到数据库
// txValue 计算 transactions.value：
//   - ERC20 transfer(address,uint256) / transferFrom(address,address,uint256)：取 calldata 里的代币数量
//   - 其它（普通主币转账、带 value 的 payable 合约调用）：取 tx.Value()
//
// 旧实现只在 len(txData)>=4 时赋值，导致普通 ETH/BTY 转账的 value 一律是 NULL。
func txValue(txData []byte, funcSelector string, txVal *big.Int) *big.Int {
	if txVal == nil {
		txVal = new(big.Int)
	}
	if len(txData) >= 4 {
		if funcSelector == "a9059cbb" && len(txData) >= 68 {
			return new(big.Int).SetBytes(txData[36:68])
		}
		if funcSelector == "23b872dd" && len(txData) >= 100 {
			return new(big.Int).SetBytes(txData[68:100])
		}
	}
	return txVal
}

func (p *Process) saveTransactionToDB(tx *types.Transaction, receipt *types.Receipt, block *types.Block, contractAddress common.Address, funcSelector, funcName string) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// 尝试获取发送者地址
	var fromAddr string
	if tx.ChainId() != nil {
		signer := types.NewEIP155Signer(tx.ChainId())
		if sender, err := types.Sender(signer, tx); err == nil {
			fromAddr = sender.Hex()
		}
	}

	var toAddr string
	if tx.To() != nil {
		toAddr = tx.To().Hex()
	}

	// 交易金额：主币转账 / 带 value 的合约调用取 tx.Value()，
	// ERC20 transfer/transferFrom 取 calldata 里的代币数量（tx.Value 通常是 0）。
	txData := tx.Data()
	value := txValue(txData, funcSelector, tx.Value())

	gasPrice := tx.GasPrice()
	var txFee *big.Int
	if gasPrice != nil && receipt.GasUsed > 0 {
		txFee = new(big.Int).Mul(gasPrice, big.NewInt(int64(receipt.GasUsed)))
	}

	// 打印 funcSelector 用于调试
	log.Debug("Saving transaction",
		"txHash", tx.Hash().Hex(),
		"funcSelector", funcSelector,
		"funcSelectorLen", len(funcSelector),
		"funcName", funcName,
		"contract", contractAddress.Hex())

	// 确保 funcSelector 不超过数据库字段长度限制
	// 注意：数据库字段已修改为 VARCHAR(50)，但为了兼容性，这里仍然检查
	finalFuncSelector := funcSelector
	if len(funcSelector) > 50 {
		log.Warn("funcSelector too long, truncating",
			"original", funcSelector,
			"length", len(funcSelector),
			"txHash", tx.Hash().Hex())
		// 截断到50个字符
		finalFuncSelector = funcSelector[:50]
	}

	dbTx := &database.Transaction{
		TxHash:          tx.Hash().Hex(),
		BlockNumber:     block.NumberU64(),
		BlockHash:       block.Hash().Hex(),
		BlockTime:       time.Unix(int64(block.Time()), 0),
		TxIndex:         uint(receipt.TransactionIndex),
		FromAddress:     normalizeAddress(fromAddr),
		ToAddress:       normalizeAddress(toAddr),
		ContractAddress: normalizeAddress(contractAddress.Hex()),
		FuncSelector:    finalFuncSelector,
		FuncName:        funcName,
		Value:           value,
		GasLimit:        tx.Gas(),
		GasUsed:         receipt.GasUsed,
		GasPrice:        gasPrice,
		TxFee:           txFee,
		Status:          int8(receipt.Status),
		TxData:          hex.EncodeToString(txData),
	}

	return p.db.SaveTransaction(dbTx)
}

// saveEventToDB 保存事件信息到数据库
func (p *Process) saveEventToDB(transfer *TransferInfo, block *types.Block, txHash common.Hash, logIndex uint) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	// Transfer事件的topic0签名
	transferEventSig := common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")

	dbEvent := &database.Event{
		TxHash:          txHash.Hex(),
		BlockNumber:     block.NumberU64(),
		BlockTime:       time.Unix(int64(block.Time()), 0),
		LogIndex:        logIndex,
		ContractAddress: normalizeAddress(transfer.TokenAddress.Hex()),
		EventName:       "Transfer",
		EventSignature:  transferEventSig.Hex(),
		FromAddress:     normalizeAddress(transfer.From.Hex()),
		ToAddress:       normalizeAddress(transfer.To.Hex()),
		Value:           transfer.Value,
		Topic0:          transferEventSig.Hex(),
		Topic1:          common.BytesToHash(transfer.From.Bytes()).Hex(),
		Topic2:          common.BytesToHash(transfer.To.Bytes()).Hex(),
	}

	return p.db.SaveEvent(dbEvent)
}

// updateBalanceInDB 更新地址余额到数据库

// normalizeApprovalAmount converts MaxUint256 (unlimited approval) to -1
// so it fits in MySQL DECIMAL(65,0). ERC20 uses MaxUint256 as sentinel for
// "unlimited allowance"; we use -1 for the same purpose.
func normalizeApprovalAmount(amount *big.Int) *big.Int {
	if txparser.IsUnlimitedApproval(amount) {
		return big.NewInt(-1)
	}
	return amount
}

func (p *Process) updateBalanceInDB(address, contractAddress common.Address, balance *big.Int, txHash common.Hash, blockNumber uint64) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}

	return p.db.UpdateTokenBalance(
		normalizeAddress(address.Hex()),
		normalizeAddress(contractAddress.Hex()),
		balance,
		txHash.Hex(),
		blockNumber,
	)
}

// touchBalanceRowInDB 在关闭扫块内联 balanceOf 时调用：若无行则插入 balance=0 与 last_tx_*；若已有行则只更新 last_tx_*（不覆盖 balance），真实余额由 runBalanceRefresher 写入。
func (p *Process) touchBalanceRowInDB(address, contractAddress common.Address, txHash common.Hash, blockNumber uint64) error {
	if p.db == nil {
		return fmt.Errorf("database not initialized")
	}
	return p.db.UpsertTokenBalanceMetadata(
		normalizeAddress(address.Hex()),
		normalizeAddress(contractAddress.Hex()),
		txHash.Hex(),
		blockNumber,
	)
}

// runBalanceRefresher 定时从链上 balanceOf 刷新 token_balances（仅更新 balance 与 last_updated_at）
func (p *Process) RunBalanceRefresher(ctx context.Context, br config.BalanceRefresherConfig) {
	interval, minAge, err := br.ParseBalanceRefresherDurations()
	if err != nil {
		log.Error("balance_refresher: invalid duration config", "err", err)
		return
	}
	batch := br.BatchSize
	if batch <= 0 {
		batch = 50
	}
	concurrency := br.Concurrency
	if concurrency <= 0 {
		concurrency = 5
	}
	log.Info("balance_refresher started",
		"interval", interval.String(),
		"batch_size", batch,
		"concurrency", concurrency,
		"min_age", minAge.String())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Info("balance_refresher stopped")
			return
		case <-ticker.C:
			p.refreshBalanceBatch(batch, minAge, concurrency)
		}
	}
}

func (p *Process) refreshBalanceBatch(batchSize int, minAge time.Duration, concurrency int) {
	if p.db == nil {
		return
	}
	rows, err := p.db.ListTokenBalanceRowsForRefresh(batchSize, minAge)
	if err != nil {
		log.Error("balance_refresher: list rows", "err", err)
		return
	}
	if len(rows) == 0 {
		return
	}

	var ok, fail atomic.Int64
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, row := range rows {
		row := row
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			addr := common.HexToAddress(row.Address)
			contract := common.HexToAddress(row.ContractAddress)
			bal, err := p.getBalanceFromContract(&contract, &addr)
			if err != nil {
				fail.Add(1)
				log.Debug("balance_refresher: balanceOf failed",
					"err", err, "address", row.Address, "contract", row.ContractAddress)
				return
			}
			err = p.db.UpdateTokenBalanceFromChain(
				normalizeAddress(row.Address),
				normalizeAddress(row.ContractAddress),
				bal,
			)
			if err != nil {
				fail.Add(1)
				log.Error("balance_refresher: update db",
					"err", err, "address", row.Address, "contract", row.ContractAddress)
				return
			}
			ok.Add(1)
		}()
	}
	wg.Wait()
	log.Info("balance_refresher tick",
		"rows", len(rows),
		"ok", ok.Load(),
		"fail", fail.Load())
}
