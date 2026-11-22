package mempool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	bsvchainhash "github.com/bitcoinsv/bsvd/chaincfg/chainhash"
	bsvwire "github.com/bitcoinsv/bsvd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/storage"
)

// installSwapMatcher enables the package hook for the test and clears it
// afterwards.
func installSwapMatcher(t *testing.T, scriptHashes []string) {
	t.Helper()
	indexer.SetSwapScriptMatcher(indexer.NewSwapScriptMatcher(true, scriptHashes, nil, 0))
	t.Cleanup(func() { indexer.SetSwapScriptMatcher(nil) })
}

func newSwapMempoolManager(t *testing.T) *MempoolManager {
	t.Helper()
	oldGlobalConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{Chain: "mvc", RPC: config.RPCConfig{Chain: "mvc"}}
	t.Cleanup(func() { config.GlobalConfig = oldGlobalConfig })

	mgr := NewMempoolManager(t.TempDir(), nil, nil, nil, nil)
	if mgr == nil {
		t.Fatalf("NewMempoolManager failed")
	}
	t.Cleanup(func() {
		mgr.MempoolIncomeDB.Close()
		mgr.MempoolSpendDB.Close()
		if mgr.MempoolSwapIncomeDB != nil {
			mgr.MempoolSwapIncomeDB.Close()
		}
		if mgr.MempoolSwapSpendDB != nil {
			mgr.MempoolSwapSpendDB.Close()
		}
		if mgr.MempoolSwapPointDB != nil {
			mgr.MempoolSwapPointDB.Close()
		}
	})
	return mgr
}

func swapPoolScript(t *testing.T, seed byte) []byte {
	t.Helper()
	script := txscript.NewScriptBuilder()
	script.AddData(bytes.Repeat([]byte{seed}, 40))
	out, err := script.Script()
	if err != nil {
		t.Fatalf("build script: %v", err)
	}
	return out
}

func buildPoolTx(t *testing.T, script []byte, prevOuts ...wire.OutPoint) *wire.MsgTx {
	t.Helper()
	tx := wire.NewMsgTx(1)
	for _, prev := range prevOuts {
		tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
	}
	tx.AddTxOut(wire.NewTxOut(1000000, script))
	tx.AddTxOut(wire.NewTxOut(5000, []byte{0x51})) // non-swap change
	return tx
}

func newTestSwapStore(t *testing.T) *storage.PebbleStore {
	t.Helper()
	store, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeSwap, 1)
	if err != nil {
		t.Fatalf("swap store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func mempoolTxHashString(tx *wire.MsgTx) string {
	hash, _ := mempoolTxHash(tx)
	return hash
}

func TestSwapMempoolChainTracking(t *testing.T) {
	script := swapPoolScript(t, 0xab)
	scriptHash := sha256Hex(script)
	installSwapMatcher(t, []string{scriptHash})
	mgr := newSwapMempoolManager(t)
	if !mgr.swapDBsReady() {
		t.Fatalf("swap mempool DBs should be ready with the matcher installed")
	}
	timeStr := strconv.FormatInt(time.Now().Unix(), 10)

	// Pool UTXO-1 exists confirmed: seed the confirmed point map.
	swapStore := newTestSwapStore(t)
	mgr.SetSwapStore(swapStore)
	utxo1Txid := strings.Repeat("11", 32)
	pointRows := map[string][]string{
		"p:" + utxo1Txid + ":0": {scriptHash + "@1000000@900000"},
	}
	if err := swapStore.BulkSetMapConcurrent(&pointRows, 1); err != nil {
		t.Fatalf("seed confirmed point row: %v", err)
	}

	// Tx A (mempool) spends confirmed UTXO-1 and produces UTXO-2 (chained
	// renewal).
	utxo1Point, err := chainhash.NewHashFromStr(utxo1Txid)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	txA := buildPoolTx(t, script, wire.OutPoint{Hash: *utxo1Point, Index: 0})
	if err := mgr.processSwapOutputs(txA, timeStr); err != nil {
		t.Fatalf("processSwapOutputs A: %v", err)
	}
	if err := mgr.processSwapInputs(txA, timeStr); err != nil {
		t.Fatalf("processSwapInputs A: %v", err)
	}

	income, spend := mgr.GetSwapMempoolLedgers(scriptHash)
	if len(income) != 1 || len(spend) != 1 {
		t.Fatalf("ledger after A: income=%v spend=%v", income, spend)
	}
	for key := range income {
		if !strings.HasPrefix(key, scriptHash+"_"+mempoolTxHashString(txA)+":0_") {
			t.Fatalf("income key = %s", key)
		}
	}
	for key := range spend {
		if !strings.HasPrefix(key, scriptHash+"_"+utxo1Txid+":0_") {
			t.Fatalf("spend key = %s", key)
		}
		if spend[key] != mempoolTxHashString(txA) {
			t.Fatalf("spend spender = %s", spend[key])
		}
	}

	// Tx B (mempool) directly spends UTXO-2 produced by A: the mempool chain.
	utxo2Point, err := chainhash.NewHashFromStr(mempoolTxHashString(txA))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	txB := buildPoolTx(t, script, wire.OutPoint{Hash: *utxo2Point, Index: 0})
	if err := mgr.processSwapOutputs(txB, timeStr); err != nil {
		t.Fatalf("processSwapOutputs B: %v", err)
	}
	if err := mgr.processSwapInputs(txB, timeStr); err != nil {
		t.Fatalf("processSwapInputs B: %v", err)
	}

	_, spend = mgr.GetSwapMempoolLedgers(scriptHash)
	if len(spend) != 2 {
		t.Fatalf("spend rows after B = %d, want 2 (UTXO-1 by A, UTXO-2 by B): %v", len(spend), spend)
	}
	income, _ = mgr.GetSwapMempoolLedgers(scriptHash)
	if len(income) != 2 {
		t.Fatalf("income rows after B = %d, want 2 (UTXO-2 by A, UTXO-3 by B)", len(income))
	}
}

func TestSwapMempoolVersion10AliasPrevout(t *testing.T) {
	script := swapPoolScript(t, 0xcd)
	scriptHash := sha256Hex(script)
	installSwapMatcher(t, []string{scriptHash})
	mgr := newSwapMempoolManager(t)
	timeStr := strconv.FormatInt(time.Now().Unix(), 10)

	// Version-10 parent: the node-form txid (GetNewHash) differs from the
	// wire form a wallet-facing spender references.
	prevHash, err := bsvchainhash.NewHashFromStr(strings.Repeat("22", 32))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	parentBsv := bsvwire.NewMsgTx(10)
	parentBsv.AddTxIn(bsvwire.NewTxIn(bsvwire.NewOutPoint(prevHash, 0), []byte{0x01}))
	parentBsv.AddTxOut(bsvwire.NewTxOut(1000000, script))

	// Convert through the wire bytes like the ZMQ path does.
	var raw bytes.Buffer
	if err := parentBsv.Serialize(&raw); err != nil {
		t.Fatalf("serialize parent: %v", err)
	}
	parentWire, err := DeserializeTransaction(raw.Bytes())
	if err != nil {
		t.Fatalf("deserialize parent: %v", err)
	}
	if err := mgr.processSwapOutputs(parentWire, timeStr); err != nil {
		t.Fatalf("processSwapOutputs parent: %v", err)
	}

	nodeForm, wireForm := mempoolTxHash(parentWire)
	if nodeForm == wireForm {
		t.Fatalf("test parent should be a version-10 tx with two distinct txid forms")
	}

	// Spender references the parent by its LEGACY (wire) txid: the alias
	// row must resolve it to the node-form point row.
	wirePoint, err := chainhash.NewHashFromStr(wireForm)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	spender := buildPoolTx(t, script, wire.OutPoint{Hash: *wirePoint, Index: 0})
	if err := mgr.processSwapInputs(spender, timeStr); err != nil {
		t.Fatalf("processSwapInputs spender: %v", err)
	}

	_, spend := mgr.GetSwapMempoolLedgers(scriptHash)
	if len(spend) != 1 {
		t.Fatalf("alias-resolved spend rows = %d, want 1: %v", len(spend), spend)
	}
	for key := range spend {
		if !strings.HasPrefix(key, scriptHash+"_"+wireForm+":0_") {
			t.Fatalf("spend key = %s, want prevout in the spender's referenced (legacy) form", key)
		}
	}
}

func TestSwapMempoolReconcileDropsEvictedRows(t *testing.T) {
	script := swapPoolScript(t, 0xef)
	scriptHash := sha256Hex(script)
	installSwapMatcher(t, []string{scriptHash})
	mgr := newSwapMempoolManager(t)

	oldTs := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)
	producer := strings.Repeat("33", 32)
	spender := strings.Repeat("44", 32)

	// Producer evicted from the node mempool: income + point rows must go.
	if err := mgr.MempoolSwapIncomeDB.AddMempolRecord(scriptHash+"_"+producer+":0_"+oldTs, []byte("1000@5151")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	if err := mgr.MempoolSwapPointDB.AddMempolRecord(producer+":0", []byte(scriptHash)); err != nil {
		t.Fatalf("seed point: %v", err)
	}
	// Spend row whose spender is still live: kept.
	if err := mgr.MempoolSwapSpendDB.AddMempolRecord(scriptHash+"_"+strings.Repeat("55", 32)+":0_"+oldTs, []byte(spender)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}

	live := map[string]struct{}{spender: {}}
	cutoff := time.Now().Add(-10 * time.Minute).Unix()
	removed, err := mgr.reconcileSwapStaleEntries(live, cutoff)
	if err != nil {
		t.Fatalf("reconcileSwapStaleEntries: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2 (evicted producer income + point)", removed)
	}
	income, spend := mgr.GetSwapMempoolLedgers(scriptHash)
	if len(income) != 0 {
		t.Fatalf("income rows should be empty after reconcile: %v", income)
	}
	if len(spend) != 1 {
		t.Fatalf("live spender's spend row must survive reconcile: %v", spend)
	}

	// Once the spender is evicted too, its spend row goes as well.
	removed, err = mgr.reconcileSwapStaleEntries(map[string]struct{}{}, cutoff)
	if err != nil {
		t.Fatalf("reconcileSwapStaleEntries second pass: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (evicted spender's spend row)", removed)
	}
}

func TestSwapMempoolDisabledWithoutMatcher(t *testing.T) {
	indexer.SetSwapScriptMatcher(nil)
	mgr := newSwapMempoolManager(t)
	if mgr.swapDBsReady() {
		t.Fatalf("swap mempool must stay disabled without a matcher")
	}
	tx := buildPoolTx(t, swapPoolScript(t, 0x01))
	if err := mgr.processSwapOutputs(tx, "1700000000"); err != nil {
		t.Fatalf("processSwapOutputs without matcher should no-op: %v", err)
	}
	if err := mgr.processSwapInputs(tx, "1700000000"); err != nil {
		t.Fatalf("processSwapInputs without matcher should no-op: %v", err)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
