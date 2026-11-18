package storage

import "testing"

func TestGetUtxoByKeyParsesTimestampedMempoolKeys(t *testing.T) {
	db, err := NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("SimpleDB.Close: %v", err)
		}
	})

	if err := db.AddMempolRecord("addr-1_tx-1:0_111", []byte("5000")); err != nil {
		t.Fatalf("AddMempolRecord tx-1:0: %v", err)
	}
	if err := db.AddMempolRecord("addr-1_tx-1:2_111", []byte("7000")); err != nil {
		t.Fatalf("AddMempolRecord tx-1:2: %v", err)
	}

	utxos, err := db.GetUtxoByKey("addr-1")
	if err != nil {
		t.Fatalf("GetUtxoByKey: %v", err)
	}
	if len(utxos) != 2 {
		t.Fatalf("expected 2 utxos, got %d", len(utxos))
	}
	if utxos[0].Address != "addr-1" || utxos[0].TxID == "" {
		t.Fatalf("expected parsed address and txid, got %+v", utxos[0])
	}
}

// A delete key without the record-key separator ("addr_P:1") prefix-matches
// sibling vout records ("addr_P:10_..."), so confirming a tx erased live
// spend records of sibling outputs still in the mempool and inflated their
// unconfirmed balance. Keys now carry the trailing separator.
func TestBatchDeleteMempolRecordSiblingVoutIsolation(t *testing.T) {
	db, err := NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("SimpleDB.Close: %v", err)
		}
	})

	records := []string{
		"addr-1_tx-1:1_111",
		"addr-1_tx-1:10_222",
		"addr-1_tx-1:11_333",
		"addr-1_tx-1:2_444",
	}
	for _, key := range records {
		if err := db.AddMempolRecord(key, []byte("5000")); err != nil {
			t.Fatalf("AddMempolRecord %s: %v", key, err)
		}
	}

	// Delete exactly tx-1:1 (record-key form with trailing separator).
	if err := db.BatchDeleteMempolRecord([]string{"addr-1_tx-1:1_"}); err != nil {
		t.Fatalf("BatchDeleteMempolRecord: %v", err)
	}

	utxos, err := db.GetUtxoByKey("addr-1")
	if err != nil {
		t.Fatalf("GetUtxoByKey: %v", err)
	}
	got := make(map[string]bool, len(utxos))
	for _, utxo := range utxos {
		got[utxo.TxID] = true
	}
	for _, live := range []string{"tx-1:10", "tx-1:11", "tx-1:2"} {
		if !got[live] {
			t.Fatalf("expected sibling record %s to survive, got %v", live, utxos)
		}
	}
	if got["tx-1:1"] {
		t.Fatalf("expected tx-1:1 record to be deleted, got %v", utxos)
	}
}
