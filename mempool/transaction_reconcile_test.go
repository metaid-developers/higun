package mempool

import (
	"strconv"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/storage"
)

func TestParseMempoolIncomeKey(t *testing.T) {
	key := "1Md4GKJ1KGhQs79jcTEqwLtjWoXmphbSXf_9a4c6311197c34bc1c06f9b9d4434acbf471499e7a7c27ecc5077808e0a011d4b:8_1795634548"
	txid, ts, ok := parseMempoolIncomeKey(key)
	if !ok {
		t.Fatalf("expected valid income key")
	}
	if txid != "9a4c6311197c34bc1c06f9b9d4434acbf471499e7a7c27ecc5077808e0a011d4b" {
		t.Fatalf("unexpected txid %q", txid)
	}
	if ts != 1795634548 {
		t.Fatalf("unexpected ts %d", ts)
	}

	for _, bad := range []string{
		"no-separators",
		"addr_only_underscore_123",
		"addr_nocolon_123",
		"addr_txid:0_notanumber",
		"",
	} {
		if _, _, ok := parseMempoolIncomeKey(bad); ok {
			t.Fatalf("expected %q to be invalid", bad)
		}
	}
}

func TestParseMempoolSpendEntry(t *testing.T) {
	key := "1Md4GKJ1KGhQs79jcTEqwLtjWoXmphbSXf_0079aea44c5c4eaf472255b029568b2a5f71c1d14369be1cb102238dee2da331:8_1795634548"
	value := "9a4c6311197c34bc1c06f9b9d4434acbf471499e7a7c27ecc5077808e0a011d4b"
	spendingTxid, ts, ok := parseMempoolSpendEntry(key, value)
	if !ok {
		t.Fatalf("expected valid spend entry")
	}
	if spendingTxid != value {
		t.Fatalf("expected spending txid from value, got %q", spendingTxid)
	}
	if ts != 1795634548 {
		t.Fatalf("unexpected ts %d", ts)
	}
	if _, _, ok := parseMempoolSpendEntry(key, ""); ok {
		t.Fatalf("expected empty value to be invalid")
	}
}

// TestReconcileSelection exercises the same parsing the sweep uses against
// records written through the real storage layer, and mirrors the
// live/stale/fresh decision of ReconcileStaleEntries.
func TestReconcileSelection(t *testing.T) {
	db, err := storage.NewSimpleDB(t.TempDir() + "/mempool_income")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	now := time.Now().Unix()
	liveTxid := "aaaa"
	deadTxid := "bbbb"
	freshTxid := "cccc"

	records := map[string]string{
		"addr_" + liveTxid + ":0_" + strconv.FormatInt(now-2*int64(time.Hour/time.Second), 10): "100",
		"addr_" + deadTxid + ":1_" + strconv.FormatInt(now-2*int64(time.Hour/time.Second), 10): "200",
		"addr_" + freshTxid + ":2_" + strconv.FormatInt(now-30*60, 10):                         "300",
	}
	for key, value := range records {
		if err := db.AddMempolRecord(key, []byte(value)); err != nil {
			t.Fatalf("seed record: %v", err)
		}
	}

	live := map[string]struct{}{liveTxid: {}}
	cutoff := now - int64(time.Hour/time.Second)

	var stale []string
	err = db.IterateKeyValues(func(key, value []byte) error {
		txid, ts, ok := parseMempoolIncomeKey(string(key))
		if ok && ts <= cutoff {
			if _, isLive := live[txid]; !isLive {
				stale = append(stale, string(key))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("iterate: %v", err)
	}
	if len(stale) != 1 {
		t.Fatalf("expected exactly 1 stale record, got %d: %v", len(stale), stale)
	}
	if !contains(stale, "addr_"+deadTxid+":1_") {
		t.Fatalf("expected the dead txid record to be selected, got %v", stale)
	}
}

func contains(list []string, prefix string) bool {
	for _, s := range list {
		if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}
