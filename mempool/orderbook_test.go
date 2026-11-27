package mempool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/storage"
	"golang.org/x/crypto/ripemd160"
)

func obTestHash160Hex(b []byte) string {
	s := sha256.Sum256(b)
	h := ripemd160.New()
	_, _ = h.Write(s[:])
	return hex.EncodeToString(h.Sum(nil))
}

func makeTestOrderbookScript(tag byte) (script []byte, codehash string) {
	code := []byte{0x76, 0xa9, 0x14, tag, 0xaa, 0xbb, 0xcc, 0x88, 0xac}
	codehash = obTestHash160Hex(code)
	script = make([]byte, len(code)+150)
	copy(script, code)
	for i := len(code); i < len(script); i++ {
		script[i] = 0x22
	}
	return script, codehash
}

func installOrderbookMatcher(t *testing.T, codehash string) {
	t.Helper()
	m := indexer.NewOrderbookScriptMatcher(true, []config.OrderbookContractConfig{
		{Name: "order_ask_v2", Codehash: codehash, TailLen: 150},
	})
	indexer.SetOrderbookScriptMatcher(m)
	t.Cleanup(func() { indexer.SetOrderbookScriptMatcher(nil) })
}

func newOrderbookMempoolManager(t *testing.T) *MempoolManager {
	t.Helper()
	oldCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{Chain: config.ChainMVC, RPC: config.RPCConfig{Chain: "mvc"}}
	t.Cleanup(func() { config.GlobalConfig = oldCfg })

	m := NewMempoolManager(t.TempDir(), nil, nil, &chaincfg.MainNetParams, nil)
	t.Cleanup(func() { m.Stop() })
	return m
}

func newTestOrderbookStore(t *testing.T) *storage.PebbleStore {
	t.Helper()
	st, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeOrderbook, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore orderbook: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOrderbookMempoolChainAndEvents(t *testing.T) {
	indexer.ResetGlobalOrderbookEventLogForTest(100)
	script, codehash := makeTestOrderbookScript(0x01)
	installOrderbookMatcher(t, codehash)
	mgr := newOrderbookMempoolManager(t)
	if !mgr.obDBsReady() {
		t.Fatalf("orderbook mempool DBs should be ready")
	}

	// Seed confirmed UTXO-1.
	obStore := newTestOrderbookStore(t)
	mgr.SetOrderbookStore(obStore)
	utxo1Txid := strings.Repeat("11", 32)
	pointRows := map[string][]string{
		"p:" + utxo1Txid + ":0": {codehash + "@100000@900000"},
	}
	if err := obStore.BulkSetMapConcurrent(&pointRows, 1); err != nil {
		t.Fatalf("seed confirmed ob point: %v", err)
	}

	timeStr := strconv.FormatInt(time.Now().Unix(), 10)
	utxo1Hash, _ := chainhash.NewHashFromStr(utxo1Txid)
	txA := buildPoolTx(t, script, wire.OutPoint{Hash: *utxo1Hash, Index: 0})
	if err := mgr.processOrderbookOutputs(txA, timeStr); err != nil {
		t.Fatalf("processOrderbookOutputs A: %v", err)
	}
	if err := mgr.processOrderbookInputs(txA, timeStr); err != nil {
		t.Fatalf("processOrderbookInputs A: %v", err)
	}

	// Chained 0-conf Tx B spending Tx A's order output.
	txAHashStr, _ := mempoolTxHash(txA)
	txAHash, _ := chainhash.NewHashFromStr(txAHashStr)
	txB := buildPoolTx(t, script, wire.OutPoint{Hash: *txAHash, Index: 0})
	if err := mgr.processOrderbookOutputs(txB, timeStr); err != nil {
		t.Fatalf("processOrderbookOutputs B: %v", err)
	}
	if err := mgr.processOrderbookInputs(txB, timeStr); err != nil {
		t.Fatalf("processOrderbookInputs B: %v", err)
	}

	income, spend := mgr.GetOrderbookMempoolLedgers(codehash)
	if len(income) != 2 || len(spend) != 2 {
		t.Fatalf("expected 2 income & 2 spend rows, got income=%d spend=%d", len(income), len(spend))
	}

	// Event log should have 4 events: A created, UTXO-1 spent, B created, A spent.
	if seq := indexer.OrderbookLatestEventSeq(); seq != 4 {
		t.Fatalf("latest event seq = %d, want 4", seq)
	}
}

func TestOrderbookMempoolVersion10Alias(t *testing.T) {
	indexer.ResetGlobalOrderbookEventLogForTest(100)
	script, codehash := makeTestOrderbookScript(0x02)
	installOrderbookMatcher(t, codehash)
	mgr := newOrderbookMempoolManager(t)
	timeStr := strconv.FormatInt(time.Now().Unix(), 10)

	// Build an MVC version-10 parent tx whose node txid != wire txid.
	parent := wire.NewMsgTx(10)
	parent.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0xaa}, Index: 0}, []byte{0x51}, nil))
	parent.AddTxOut(wire.NewTxOut(50000, script))
	var raw bytes.Buffer
	if err := parent.Serialize(&raw); err != nil {
		t.Fatalf("serialize parent: %v", err)
	}
	parentWire, err := DeserializeTransaction(raw.Bytes())
	if err != nil {
		t.Fatalf("deserialize parent: %v", err)
	}
	if err := mgr.processOrderbookOutputs(parentWire, timeStr); err != nil {
		t.Fatalf("processOrderbookOutputs parent: %v", err)
	}

	nodeForm, wireForm := mempoolTxHash(parentWire)
	if nodeForm == wireForm {
		t.Fatalf("expected distinct nodeForm and wireForm for MVC v10 tx")
	}

	// Spender references the legacy wireForm outpoint.
	wireHash, _ := chainhash.NewHashFromStr(wireForm)
	spender := buildPoolTx(t, script, wire.OutPoint{Hash: *wireHash, Index: 0})
	if err := mgr.processOrderbookInputs(spender, timeStr); err != nil {
		t.Fatalf("processOrderbookInputs spender: %v", err)
	}

	_, spend := mgr.GetOrderbookMempoolLedgers(codehash)
	if len(spend) != 1 {
		t.Fatalf("expected 1 alias-resolved spend row, got %v", spend)
	}
	for k := range spend {
		if !strings.Contains(k, nodeForm+":0") {
			t.Fatalf("spend row key %q should use canonical nodeForm %s:0", k, nodeForm)
		}
	}
}

func TestOrderbookMempoolEvictionTriggersReset(t *testing.T) {
	logBuf := indexer.ResetGlobalOrderbookEventLogForTest(100)
	_, codehash := makeTestOrderbookScript(0x03)
	installOrderbookMatcher(t, codehash)
	mgr := newOrderbookMempoolManager(t)

	oldTS := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)
	evictedTx := strings.Repeat("aa", 32)
	if err := mgr.MempoolOrderbookIncomeDB.AddMempolRecord(codehash+"_"+evictedTx+":0_"+oldTS, []byte("1000@51")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	if err := mgr.MempoolOrderbookPointDB.AddMempolRecord(evictedTx+":0", []byte(codehash)); err != nil {
		t.Fatalf("seed point: %v", err)
	}

	beforeSeq := logBuf.Record(indexer.OrderbookEvent{Type: "created", Codehash: codehash, TxID: evictedTx, Vout: 0})
	cutoff := time.Now().Add(-10 * time.Minute).Unix()
	removed, err := mgr.reconcileOrderbookStaleEntries(map[string]struct{}{}, cutoff)
	if err != nil {
		t.Fatalf("reconcileOrderbookStaleEntries: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	page := logBuf.QueryAfter(beforeSeq, 10)
	if !page.ResetRequired {
		t.Fatalf("eviction must set ResetRequired=true for pre-eviction cursor")
	}
}
