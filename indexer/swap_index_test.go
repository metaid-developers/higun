package indexer

import (
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func newSwapTestIndexer(t *testing.T) *UTXOIndexer {
	t.Helper()
	oldGlobalConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{MemUTXOMaxCount: 1, BatchSize: 100, Workers: 1}
	t.Cleanup(func() { config.GlobalConfig = oldGlobalConfig })

	dataDir := t.TempDir()
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		t.Fatalf("NewMetaStore: %v", err)
	}
	t.Cleanup(func() { _ = metaStore.Close() })

	swapStore, err := storage.NewPebbleStore(config.IndexerParams{}, dataDir, storage.StoreTypeSwap, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore swap: %v", err)
	}
	t.Cleanup(func() { _ = swapStore.Close() })

	return &UTXOIndexer{
		metaStore: metaStore,
		swapStore: swapStore,
	}
}

// writeSwapIncome mirrors the indexIncome batch writes: point rows are set,
// income rows merge.
func writeSwapIncome(t *testing.T, idx *UTXOIndexer, upd swapIncomeUpdate) {
	t.Helper()
	pointRows := make(map[string][]string, 1)
	incomeRows := make(map[string][]string, 1)
	_ = accumulateSwapIncome(upd, pointRows, incomeRows)
	if err := idx.swapStore.BulkSetMapConcurrent(&pointRows, 1); err != nil {
		t.Fatalf("bulk set swap point rows: %v", err)
	}
	if err := idx.swapStore.BulkMergeMapConcurrent(&incomeRows, 1); err != nil {
		t.Fatalf("bulk merge swap income rows: %v", err)
	}
}

func writeSwapSpend(t *testing.T, idx *UTXOIndexer, upd swapSpendUpdate) {
	t.Helper()
	spendRows := make(map[string][]string, 1)
	_ = accumulateSwapSpend(upd, spendRows)
	if err := idx.swapStore.BulkMergeMapConcurrent(&spendRows, 1); err != nil {
		t.Fatalf("bulk merge swap spend rows: %v", err)
	}
}

func hashOfHex(t *testing.T, scriptHex string) string {
	t.Helper()
	return swapScriptHashOf(scriptHex)
}

func TestGetSwapUTXOsNetsConfirmedSpends(t *testing.T) {
	idx := newSwapTestIndexer(t)
	scriptHex := strings.Repeat("51", 48)
	hash := hashOfHex(t, scriptHex)

	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-live:0", ScriptHash: hash, Amount: "1000000", Height: "900000", ScriptHex: scriptHex})
	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-spent:1", ScriptHash: hash, Amount: "2000000", Height: "899999", ScriptHex: scriptHex})
	writeSwapSpend(t, idx, swapSpendUpdate{Point: "tx-spent:1", ScriptHash: hash, Spender: "tx-spender", Height: "900001"})

	// Default view: only unspent rows.
	unspent, err := idx.GetSwapUTXOs(hash, "", false, false)
	if err != nil {
		t.Fatalf("GetSwapUTXOs: %v", err)
	}
	if len(unspent) != 1 || unspent[0].TxID != "tx-live" || unspent[0].Vout != 0 {
		t.Fatalf("unspent view = %+v", unspent)
	}
	if unspent[0].Satoshis != 1000000 || unspent[0].Height != 900000 || unspent[0].Mempool || unspent[0].SpentBy != nil {
		t.Fatalf("unexpected unspent row: %+v", unspent[0])
	}
	if unspent[0].ScriptHex != scriptHex {
		t.Fatalf("scriptHex = %s", unspent[0].ScriptHex)
	}

	// Spent view: both rows, spentBy populated for the spent one.
	all, err := idx.GetSwapUTXOs(hash, "", true, false)
	if err != nil {
		t.Fatalf("GetSwapUTXOs spent view: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("spent view len = %d, want 2", len(all))
	}
	var spentRow *SwapUTXO
	for i := range all {
		if all[i].TxID == "tx-spent" {
			spentRow = &all[i]
		}
	}
	if spentRow == nil || spentRow.SpentBy == nil || *spentRow.SpentBy != "tx-spender" {
		t.Fatalf("spent row missing spentBy: %+v", spentRow)
	}
}

func TestGetSwapUTXOsMergesMempoolView(t *testing.T) {
	idx := newSwapTestIndexer(t)
	scriptHex := strings.Repeat("52", 48)
	hash := hashOfHex(t, scriptHex)

	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-confirmed:0", ScriptHash: hash, Amount: "500000", Height: "900100", ScriptHex: scriptHex})

	// Mempool ledger stub: one unconfirmed pool output and one pending spend
	// of the confirmed output (0-conf chained renewal).
	idx.mempoolManager = &stubMempoolManager{
		swapIncome: map[string]string{
			hash + "_tx-mempool:0_1700000200": "700000@" + scriptHex,
		},
		swapSpend: map[string]string{
			hash + "_tx-confirmed:0_1700000201": "tx-pending-spender",
		},
	}

	utxos, err := idx.GetSwapUTXOs(hash, "", false, true)
	if err != nil {
		t.Fatalf("GetSwapUTXOs: %v", err)
	}
	if len(utxos) != 1 {
		t.Fatalf("live mempool view len = %d, want 1 (confirmed drained + mempool new): %+v", len(utxos), utxos)
	}
	row := utxos[0]
	if !row.Mempool || row.TxID != "tx-mempool" || row.Satoshis != 700000 || row.Height != 0 {
		t.Fatalf("unexpected mempool row: %+v", row)
	}

	// Spent view must also expose the confirmed row drained by the pending
	// spender, with its mempool spentBy.
	all, err := idx.GetSwapUTXOs(hash, "", true, true)
	if err != nil {
		t.Fatalf("GetSwapUTXOs spent view: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("spent mempool view len = %d, want 2: %+v", len(all), all)
	}
	var drained *SwapUTXO
	for i := range all {
		if all[i].TxID == "tx-confirmed" {
			drained = &all[i]
		}
	}
	if drained == nil || drained.SpentBy == nil || *drained.SpentBy != "tx-pending-spender" {
		t.Fatalf("confirmed row should carry mempool spentBy: %+v", drained)
	}
}

func TestGetSwapUTXOsTxidModeResolvesScripthashes(t *testing.T) {
	idx := newSwapTestIndexer(t)
	scriptHexA := strings.Repeat("53", 48)
	scriptHexB := strings.Repeat("54", 48)
	hashA := hashOfHex(t, scriptHexA)
	hashB := hashOfHex(t, scriptHexB)

	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-mixed:0", ScriptHash: hashA, Amount: "1", Height: "900000", ScriptHex: scriptHexA})
	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-mixed:2", ScriptHash: hashB, Amount: "2", Height: "900000", ScriptHex: scriptHexB})
	// A non-swap output of the same tx must not appear.
	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "other-tx:5", ScriptHash: hashA, Amount: "3", Height: "899999", ScriptHex: scriptHexA})

	// txid mode without scripthash: both pool outputs of tx-mixed.
	utxos, err := idx.GetSwapUTXOs("", "tx-mixed", false, false)
	if err != nil {
		t.Fatalf("GetSwapUTXOs txid mode: %v", err)
	}
	if len(utxos) != 2 {
		t.Fatalf("txid mode len = %d, want 2: %+v", len(utxos), utxos)
	}
	seenVouts := map[uint32]string{}
	for _, row := range utxos {
		seenVouts[row.Vout] = row.ScriptHex
	}
	if seenVouts[0] != scriptHexA || seenVouts[2] != scriptHexB {
		t.Fatalf("txid mode rows = %+v", utxos)
	}

	// Narrow with scripthash too.
	utxos, err = idx.GetSwapUTXOs(hashB, "tx-mixed", false, false)
	if err != nil {
		t.Fatalf("GetSwapUTXOs narrowed: %v", err)
	}
	if len(utxos) != 1 || utxos[0].Vout != 2 {
		t.Fatalf("narrowed rows = %+v", utxos)
	}
}

func TestGetSwapUTXOsDisabledWithoutStore(t *testing.T) {
	oldGlobalConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	t.Cleanup(func() { config.GlobalConfig = oldGlobalConfig })

	idx := &UTXOIndexer{}
	if _, err := idx.GetSwapUTXOs(strings.Repeat("a", 64), "", false, false); err != ErrSwapIndexDisabled {
		t.Fatalf("err = %v, want ErrSwapIndexDisabled", err)
	}
}

func TestGetSwapUTXOsRejectsInvalidScripthash(t *testing.T) {
	idx := newSwapTestIndexer(t)
	if _, err := idx.GetSwapUTXOs("zz-not-64-hex", "", false, false); err == nil {
		t.Fatalf("expected error for invalid scripthash")
	}
	if _, err := idx.GetSwapUTXOs("", "", false, false); err == nil {
		t.Fatalf("expected error when both parameters are empty")
	}
}

func TestResolveSwapPointsBatch(t *testing.T) {
	idx := newSwapTestIndexer(t)
	scriptHex := strings.Repeat("55", 48)
	hash := hashOfHex(t, scriptHex)

	writeSwapIncome(t, idx, swapIncomeUpdate{Point: "tx-parent:0", ScriptHash: hash, Amount: "9", Height: "900000", ScriptHex: scriptHex})

	resolved, err := idx.resolveSwapPointsBatch([]string{"tx-parent:0", "tx-unknown:1"}, 2)
	if err != nil {
		t.Fatalf("resolveSwapPointsBatch: %v", err)
	}
	if len(resolved) != 1 || resolved["tx-parent:0"] != hash {
		t.Fatalf("resolved = %+v", resolved)
	}
	if idx.resolveSwapPoint("tx-parent:0") != hash {
		t.Fatalf("resolveSwapPoint miss")
	}
	if idx.resolveSwapPoint("tx-unknown:1") != "" {
		t.Fatalf("unknown point should resolve empty")
	}
}
