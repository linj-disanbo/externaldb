//go:build integration

// MySQL 集成测试：验证建表 DDL 不再出现在热路径上（只看建表次数，不依赖链）。
//
//	TEST_DSN='root:testpw@tcp(127.0.0.1:13306)/token_scanner?charset=utf8mb4&parseTime=True&loc=Local' \
//	  go test -tags=integration ./erc20/database/ -run InitTables -v
package database

import (
	"math/big"
	"testing"
	"time"
)

// createTableCount 统计某张表的 CREATE TABLE 语句执行次数（performance_schema digest）
func createTableCount(t *testing.T, db *DB, table string) int64 {
	t.Helper()
	var n int64
	like := "%CREATE TABLE IF NOT EXISTS `" + table + "`%"
	err := db.conn.QueryRow(`SELECT COALESCE(SUM(COUNT_STAR), 0)
		FROM performance_schema.events_statements_summary_by_digest
		WHERE SCHEMA_NAME = DATABASE() AND DIGEST_TEXT LIKE ?`, like).Scan(&n)
	if err != nil {
		t.Fatalf("query digest count: %v", err)
	}
	return n
}

// TestInitTablesOnlyOnce 建表只做一次：InitTables 之后反复走热路径方法，DDL 次数不再增长。
func TestInitTablesOnlyOnce(t *testing.T) {
	db := testDB(t)

	// 干净起点：删掉本次要用的三张表，确保 DDL 真的会执行
	for _, q := range []string{
		`DROP TABLE IF EXISTS scan_progress`,
		`DROP TABLE IF EXISTS scan_seq_marker`,
		`DROP TABLE IF EXISTS token_allowances`,
	} {
		if _, err := db.conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// 用增量判据（同一 MySQL 里可能还有别的用例跑过同样的 DDL）
	baseline := make(map[string]int64, 3)
	for _, tb := range []string{"scan_progress", "scan_seq_marker", "token_allowances"} {
		baseline[tb] = createTableCount(t, db, tb)
	}

	if err := db.InitTables(); err != nil {
		t.Fatalf("InitTables: %v", err)
	}
	for _, tb := range []string{"scan_progress", "scan_seq_marker", "token_allowances"} {
		if got := createTableCount(t, db, tb) - baseline[tb]; got != 1 {
			t.Fatalf("%s: InitTables 之后建表次数 = %d, want 1", tb, got)
		}
	}

	// 模拟热路径：每块写 marker/progress、每个 Approval 写 allowance
	for i := uint64(1); i <= 20; i++ {
		if err := db.SaveSeqMarker(&SeqMarker{Seq: i, Height: i + 100, Hash: "0xabc", Type: 1}); err != nil {
			t.Fatalf("SaveSeqMarker: %v", err)
		}
		if err := db.UpdateScanProgress(i, "0xabc", time.Now(), i); err != nil {
			t.Fatalf("UpdateScanProgress: %v", err)
		}
		if err := db.UpsertAllowance("0xowner", "0xspender", "0xcontract", big.NewInt(int64(i)), "0xtx", i); err != nil {
			t.Fatalf("UpsertAllowance: %v", err)
		}
	}
	// 查询路径也不该建表
	if _, err := db.GetScanProgress(); err != nil {
		t.Fatalf("GetScanProgress: %v", err)
	}
	if _, err := db.MaxSeqMarker(); err != nil {
		t.Fatalf("MaxSeqMarker: %v", err)
	}

	for _, tb := range []string{"scan_progress", "scan_seq_marker", "token_allowances"} {
		if got := createTableCount(t, db, tb) - baseline[tb]; got != 1 {
			t.Fatalf("%s: 20 轮热路径之后建表次数 = %d, want 1（DDL 又跑到热路径上了）", tb, got)
		}
	}

	// 数据确实写进去了
	var n int64
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM scan_seq_marker`).Scan(&n); err != nil || n != 20 {
		t.Fatalf("scan_seq_marker 行数 = %d, err=%v, want 20", n, err)
	}
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM token_allowances`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("token_allowances 行数 = %d, err=%v, want 1", n, err)
	}
}
