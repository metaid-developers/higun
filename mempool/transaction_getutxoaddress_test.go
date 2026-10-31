package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// Mempool rows live under the mem: prefix so confirmed rows written by the
// indexer are never shadowed; GetUtxoAddress resolves confirmed rows first
// (by vout) and falls back to the mempool row.
func TestGetUtxoAddressPrefersConfirmedRowAndMemFallback(t *testing.T) {
	oldConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{ZMQAddress: []string{"tcp://127.0.0.1:28333"}}
	defer func() { config.GlobalConfig = oldConfig }()

	utxoStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeUTXO, 2)
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer utxoStore.Close()

	m := NewMempoolManager(t.TempDir(), utxoStore, nil, nil, []string{"tcp://127.0.0.1:28332"})
	defer m.Stop()

	// Mixed confirmed row (mempool-era prefix + vout-carrying entries).
	if err := utxoStore.Set([]byte("txC"), []byte(",1M1AY@100300@1700,1LFYPB@175808@1700,1M1AY@100300@1700@0,1LFYPB@175808@1700@1")); err != nil {
		t.Fatalf("seed confirmed row: %v", err)
	}
	// Mempool-only row.
	if err := utxoStore.Set([]byte(mempoolTxRowPrefix+"txM"), []byte("1M1AY@100300@1700,1LFYPB@175808@1700")); err != nil {
		t.Fatalf("seed mempool row: %v", err)
	}

	got, err := m.GetUtxoAddress("txC", 1)
	if err != nil || got != "1LFYPB" {
		t.Fatalf("confirmed vout 1 = %q err=%v, want 1LFYPB", got, err)
	}
	got, err = m.GetUtxoAddress("txM", 0)
	if err != nil || got != "1M1AY" {
		t.Fatalf("mempool vout 0 = %q err=%v, want 1M1AY", got, err)
	}
	if _, err := m.GetUtxoAddress("txMissing", 0); err == nil {
		t.Fatal("expected error for missing tx")
	}
}

func TestResolveAddressFromNodeNilClient(t *testing.T) {
	oldConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	defer func() { config.GlobalConfig = oldConfig }()

	m := NewMempoolManager(t.TempDir(), nil, nil, nil, nil)
	defer m.Stop()

	if _, err := m.resolveAddressFromNode("1111111111111111111111111111111111111111111111111111111111111111", 0); err == nil {
		t.Fatal("expected error when no chain client is configured")
	}
}

// A spend whose parent resolves neither from the confirmed row, the mem: row,
// nor the node fallback must be skipped without writing a half-keyed record.
func TestProcessInputsSkipsUnresolvableInput(t *testing.T) {
	oldConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	defer func() { config.GlobalConfig = oldConfig }()

	utxoStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeUTXO, 2)
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer utxoStore.Close()

	m := NewMempoolManager(t.TempDir(), utxoStore, nil, nil, nil)
	defer m.Stop()

	seedPrev, _ := chainhash.NewHashFromStr("1111111111111111111111111111111111111111111111111111111111111111")
	if err := utxoStore.Set([]byte(seedPrev.String()), []byte("1LFYPB@100@0")); err != nil {
		t.Fatalf("seed confirmed row: %v", err)
	}
	missPrev, _ := chainhash.NewHashFromStr("2222222222222222222222222222222222222222222222222222222222222222")

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *seedPrev, Index: 0}, nil, nil))
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *missPrev, Index: 0}, nil, nil))
	if err := m.processInputs(tx, "1700000000"); err != nil {
		t.Fatalf("processInputs: %v", err)
	}

	income, _ := m.MempoolSpendDB.GetByPrefix("1LFYPB")
	if len(income) != 1 {
		t.Fatalf("expected exactly 1 spend record for the seeded parent, got %d", len(income))
	}
	missRecords, _ := m.MempoolSpendDB.GetByPrefix(missPrev.String())
	if len(missRecords) != 0 {
		t.Fatalf("expected no spend record for the unresolvable parent, got %d", len(missRecords))
	}
}
