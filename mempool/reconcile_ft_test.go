package mempool

import (
	"strings"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/storage"
)

// The FT eviction sweep drops mempool rows whose transaction is gone from
// the node mempool (both public and node txid forms consulted) and older
// than the age floor; live rows and rows inside the age floor survive.
func TestFtReconcileSweepRemovesOnlyStaleRows(t *testing.T) {
	db, err := storage.NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	defer db.Close()

	now := time.Now().Unix()
	old := now - 3600

	// stale income row (dual keys via AddRecord), live outpoint
	staleOP := "staleTx111111111111111111111111111111111111111111111111111111111111:0"
	staleAddr := "1FtStaleAddress"
	val := "codeHash@genesis@sId@100@0@546@" + itoa(old)
	if err := db.AddRecord(staleOP, staleAddr, []byte(val)); err != nil {
		t.Fatalf("seed stale income: %v", err)
	}
	// live income row (dual keys)
	liveOP := "liveTx11111111111111111111111111111111111111111111111111111111111111:0"
	if err := db.AddRecord(liveOP, staleAddr, []byte("codeHash@genesis@sId@100@0@546@"+itoa(now))); err != nil {
		t.Fatalf("seed live income: %v", err)
	}
	// stale but inside the age floor
	freshOP := "freshTx1111111111111111111111111111111111111111111111111111111111111:0"
	if err := db.AddRecord(freshOP, staleAddr, []byte("codeHash@genesis@sId@100@0@546@"+itoa(now-60))); err != nil {
		t.Fatalf("seed fresh income: %v", err)
	}

	live := map[string]struct{}{
		"liveTx11111111111111111111111111111111111111111111111111111111111111": {},
	}
	keys, checked, err := sweepSimpleDBRows(db, live, now-600, mempoolSweepSpec{db: db}, nil)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if checked != 6 { // 3 rows × 2 dual keys
		t.Fatalf("expected 6 keys checked, got %d", checked)
	}
	if len(keys) != 2 {
		t.Fatalf("expected exactly 2 stale keys (dual-key row), got %v", keys)
	}
	for _, k := range keys {
		if !strings.Contains(k, staleOP) {
			t.Fatalf("expected stale-row key, got %q", k)
		}
	}
}

func TestFtReconcileSweepSpendRowsUseSpenderLiveness(t *testing.T) {
	db, err := storage.NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	defer db.Close()

	now := time.Now().Unix()
	old := now - 3600
	// spend row: stale by timestamp, but the SPENDING tx is live → survive
	spentOP := "spentTx11111111111111111111111111111111111111111111111111111111111111:0"
	spender := "spenderTx11111111111111111111111111111111111111111111111111111111"
	val := "codeHash@genesis@sId@100@0@546@" + itoa(old) + "@" + spender
	if err := db.AddRecord(spentOP, "1FtAddr", []byte(val)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}
	live := map[string]struct{}{spender: {}}
	keys, _, err := sweepSimpleDBRows(db, live, now-600, mempoolSweepSpec{db: db, spenderInValue: true}, nil)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("live spender must survive, got %v", keys)
	}
}

func TestFtReconcileSweepAliasResolvesPublicForm(t *testing.T) {
	db, err := storage.NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	defer db.Close()

	now := time.Now().Unix()
	old := now - 3600
	// row carries the PUBLIC txid; the node mempool lists the NODE form
	publicTx := strings.Repeat("a", 60) + "1234" // exactly 64 chars
	nodeTx := strings.Repeat("b", 60) + "5678" // exactly 64 chars
	publicOP := publicTx + ":0"
	if err := db.AddRecord(publicOP, "1FtAddr", []byte("codeHash@genesis@sId@100@0@546@"+itoa(old))); err != nil {
		t.Fatalf("seed: %v", err)
	}
	live := map[string]struct{}{nodeTx: {}}

	// without a resolver: public form not in live set → row considered stale
	keys, _, err := sweepSimpleDBRows(db, live, now-600, mempoolSweepSpec{db: db}, nil)
	if err != nil {
		t.Fatalf("sweep no-resolver: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("no-resolver sweep should flag the row, got %v", keys)
	}

	// with the alias resolver: public → node form → live → survive
	resolve := func(txid string) string {
		if txid == publicTx {
			return nodeTx
		}
		return ""
	}
	keys2, _, err := sweepSimpleDBRows(db, live, now-600, mempoolSweepSpec{db: db}, resolve)
	if err != nil {
		t.Fatalf("sweep resolver: %v", err)
	}
	if len(keys2) != 0 {
		t.Fatalf("alias-resolved live row must survive, got %v", keys2)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	if neg {
		return "-" + digits
	}
	return digits
}
