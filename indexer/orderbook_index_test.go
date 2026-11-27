package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
	"golang.org/x/crypto/ripemd160"
)

func obHash160Hex(b []byte) string {
	s := sha256.Sum256(b)
	h := ripemd160.New()
	_, _ = h.Write(s[:])
	return hex.EncodeToString(h.Sum(nil))
}

func makeOrderScript(codePrefix []byte, tailLen int, fill byte) []byte {
	out := make([]byte, len(codePrefix)+tailLen)
	copy(out, codePrefix)
	for i := len(codePrefix); i < len(out); i++ {
		out[i] = fill
	}
	return out
}

func newOrderbookTestIndexer(t *testing.T) *UTXOIndexer {
	t.Helper()
	oldCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{MemUTXOMaxCount: 1, BatchSize: 100, Workers: 1}
	t.Cleanup(func() { config.GlobalConfig = oldCfg })

	dataDir := t.TempDir()
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		t.Fatalf("NewMetaStore: %v", err)
	}
	t.Cleanup(func() { _ = metaStore.Close() })

	obStore, err := storage.NewPebbleStore(config.IndexerParams{}, dataDir, storage.StoreTypeOrderbook, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore orderbook: %v", err)
	}
	t.Cleanup(func() { _ = obStore.Close() })

	return &UTXOIndexer{
		metaStore:      metaStore,
		orderbookStore: obStore,
	}
}

func writeOrderbookIncome(t *testing.T, idx *UTXOIndexer, upd obIncomeUpdate) {
	t.Helper()
	pointRows := make(map[string][]string, 1)
	incomeRows := make(map[string][]string, 1)
	_ = accumulateOrderbookIncome(upd, pointRows, incomeRows)
	if err := idx.orderbookStore.BulkSetMapConcurrent(&pointRows, 1); err != nil {
		t.Fatalf("bulk set ob point rows: %v", err)
	}
	if err := idx.orderbookStore.BulkMergeMapConcurrent(&incomeRows, 1); err != nil {
		t.Fatalf("bulk merge ob income rows: %v", err)
	}
}

func writeOrderbookSpend(t *testing.T, idx *UTXOIndexer, upd obSpendUpdate) {
	t.Helper()
	spendRows := make(map[string][]string, 1)
	_ = accumulateOrderbookSpend(upd, spendRows)
	if err := idx.orderbookStore.BulkMergeMapConcurrent(&spendRows, 1); err != nil {
		t.Fatalf("bulk merge ob spend rows: %v", err)
	}
}

type mockOrderbookMempool struct {
	MempoolManager
	income map[string]string
	spend  map[string]string
}

func (m *mockOrderbookMempool) GetOrderbookMempoolLedgers(codehash string) (map[string]string, map[string]string) {
	return m.income, m.spend
}
func (m *mockOrderbookMempool) BatchDeleteOrderbookIncome(list []string) error { return nil }
func (m *mockOrderbookMempool) BatchDeleteOrderbookSpend(list []string) error  { return nil }
func (m *mockOrderbookMempool) DeleteOrderbookPoint(point string) error        { return nil }

func TestOrderbookScriptMatcherMultiContract(t *testing.T) {
	askCode := []byte{0x76, 0xa9, 0x14, 0xaa, 0xbb, 0xcc, 0xdd, 0x88, 0xac}
	bidCode := []byte{0x76, 0xa9, 0x14, 0x11, 0x22, 0x33, 0x44, 0x88, 0xac}
	askHash := obHash160Hex(askCode)
	bidHash := obHash160Hex(bidCode)

	m := NewOrderbookScriptMatcher(true, []config.OrderbookContractConfig{
		{Name: "order_ask_v2", Codehash: strings.ToUpper(askHash), TailLen: 150},
		{Name: "order_bid_v2", Codehash: bidHash, TailLen: 150},
	})
	if m == nil {
		t.Fatalf("expected non-nil matcher")
	}

	askScript := makeOrderScript(askCode, 150, 0x01)
	bidScript := makeOrderScript(bidCode, 150, 0x02)
	otherScript := makeOrderScript([]byte{0x51, 0x52, 0x53}, 150, 0x03)
	shortScript := make([]byte, 150)

	if hexOut, ch := m.Match(askScript); ch != askHash || hexOut != hex.EncodeToString(askScript) {
		t.Fatalf("ask match got (%s, %s), want codehash %s", hexOut, ch, askHash)
	}
	if _, ch := m.Match(bidScript); ch != bidHash {
		t.Fatalf("bid match got %s, want %s", ch, bidHash)
	}
	if _, ch := m.Match(otherScript); ch != "" {
		t.Fatalf("unexpected match for non-whitelisted script: %s", ch)
	}
	if _, ch := m.Match(shortScript); ch != "" {
		t.Fatalf("short script (<= tailLen) must not match: %s", ch)
	}

	// Disabled matcher returns nil.
	if disabled := NewOrderbookScriptMatcher(false, []config.OrderbookContractConfig{
		{Name: "order_ask_v2", Codehash: askHash, TailLen: 150},
	}); disabled != nil {
		t.Fatalf("expected nil matcher when disabled")
	}
}

func TestOrderbookEventLogCursorOverflowAndReset(t *testing.T) {
	logBuf := NewOrderbookEventLog(3)

	s1 := logBuf.Record(OrderbookEvent{Type: "created", TxID: "tx1", Vout: 0})
	s2 := logBuf.Record(OrderbookEvent{Type: "created", TxID: "tx2", Vout: 0})
	s3 := logBuf.Record(OrderbookEvent{Type: "spent", TxID: "tx1", Vout: 0, SpentBy: "tx3"})
	if s1 != 1 || s2 != 2 || s3 != 3 {
		t.Fatalf("unexpected seqs: %d %d %d", s1, s2, s3)
	}

	// Paginated query afterSeq=0, limit=2.
	p1 := logBuf.QueryAfter(0, 2)
	if p1.ResetRequired || p1.LatestSeq != 3 || len(p1.Events) != 2 || p1.Events[0].Seq != 1 || p1.Events[1].Seq != 2 {
		t.Fatalf("unexpected p1: %+v", p1)
	}
	p2 := logBuf.QueryAfter(2, 2)
	if p2.ResetRequired || len(p2.Events) != 1 || p2.Events[0].Seq != 3 {
		t.Fatalf("unexpected p2: %+v", p2)
	}

	// Push 4th event -> ring buffer evicts seq 1 (minSeq becomes 2).
	logBuf.Record(OrderbookEvent{Type: "created", TxID: "tx4", Vout: 0})
	lagged := logBuf.QueryAfter(0, 10)
	if !lagged.ResetRequired || lagged.LatestSeq != 4 {
		t.Fatalf("lagged consumer (afterSeq=0 < minSeq-1) must get ResetRequired=true: %+v", lagged)
	}
	caughtUp := logBuf.QueryAfter(1, 10)
	if caughtUp.ResetRequired || len(caughtUp.Events) != 3 || caughtUp.Events[0].Seq != 2 {
		t.Fatalf("afterSeq=1 should read seqs 2..4 cleanly: %+v", caughtUp)
	}

	// TriggerReset (reorg / rebuild) invalidates all earlier cursors.
	resetSeq := logBuf.TriggerReset()
	if resetSeq != 5 {
		t.Fatalf("resetSeq = %d, want 5", resetSeq)
	}
	stale := logBuf.QueryAfter(4, 10)
	if !stale.ResetRequired || stale.LatestSeq != 5 {
		t.Fatalf("pre-reset cursor must get ResetRequired=true: %+v", stale)
	}
	fresh := logBuf.QueryAfter(resetSeq, 10)
	if fresh.ResetRequired || len(fresh.Events) != 0 || fresh.LatestSeq != 5 {
		t.Fatalf("post-reset cursor should be clean: %+v", fresh)
	}
	logBuf.Record(OrderbookEvent{Type: "created", TxID: "tx5", Vout: 0})
	afterReset := logBuf.QueryAfter(resetSeq, 10)
	if afterReset.ResetRequired || len(afterReset.Events) != 1 || afterReset.Events[0].Seq != 6 {
		t.Fatalf("events after reset must stream cleanly: %+v", afterReset)
	}
}

func TestGetOrderbookUTXOsMergeAndPagination(t *testing.T) {
	ResetGlobalOrderbookEventLogForTest(100)
	idx := newOrderbookTestIndexer(t)
	codehash := strings.Repeat("a", 40)
	scriptHex := strings.Repeat("51", 160)

	// Confirmed: tx1 (live), tx2 (confirmed spent), tx3 (spent in mempool).
	writeOrderbookIncome(t, idx, obIncomeUpdate{Point: "tx1:0", Codehash: codehash, Amount: "1000", Height: "900001", ScriptHex: scriptHex})
	writeOrderbookIncome(t, idx, obIncomeUpdate{Point: "tx2:0", Codehash: codehash, Amount: "2000", Height: "900001", ScriptHex: scriptHex})
	writeOrderbookIncome(t, idx, obIncomeUpdate{Point: "tx3:0", Codehash: codehash, Amount: "3000", Height: "900002", ScriptHex: scriptHex})
	writeOrderbookSpend(t, idx, obSpendUpdate{Point: "tx2:0", Codehash: codehash, Spender: "tx2-spend", Height: "900003"})

	// Mempool: tx4 (live), tx5 (created & spent in mempool), plus mempool spend of confirmed tx3.
	idx.mempoolManager = &mockOrderbookMempool{
		income: map[string]string{
			codehash + "_tx4:0_1700000001": "4000@" + scriptHex,
			codehash + "_tx5:0_1700000002": "5000@" + scriptHex,
		},
		spend: map[string]string{
			codehash + "_tx3:0_1700000003": "tx3-mem-spend",
			codehash + "_tx5:0_1700000004": "tx5-mem-spend",
		},
	}

	RecordOrderbookEvent(OrderbookEvent{Type: "created", Codehash: codehash, TxID: "tx4", Vout: 0})

	// Unspent + mempool -> only tx1 (confirmed) and tx4 (mempool).
	page1, err := idx.GetOrderbookUTXOs(codehash, "", 1, false, true)
	if err != nil {
		t.Fatalf("GetOrderbookUTXOs page1: %v", err)
	}
	if page1.Seq != 1 || len(page1.Items) != 1 || page1.Items[0].TxID != "tx1" || page1.NextCursor != "tx1:0" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	page2, err := idx.GetOrderbookUTXOs(codehash, page1.NextCursor, 10, false, true)
	if err != nil {
		t.Fatalf("GetOrderbookUTXOs page2: %v", err)
	}
	if len(page2.Items) != 1 || page2.Items[0].TxID != "tx4" || !page2.Items[0].Mempool || page2.NextCursor != "" {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// Unspent without mempool -> tx1 and tx3 (tx3's spend is only in mempool).
	confOnly, err := idx.GetOrderbookUTXOs(codehash, "", 10, false, false)
	if err != nil {
		t.Fatalf("GetOrderbookUTXOs confirmed only: %v", err)
	}
	if len(confOnly.Items) != 2 || confOnly.Items[0].TxID != "tx1" || confOnly.Items[1].TxID != "tx3" {
		t.Fatalf("unexpected confirmed-only view: %+v", confOnly.Items)
	}

	// Include spent + mempool -> all 5 items with SpentBy populated for tx2, tx3, tx5.
	allPage, err := idx.GetOrderbookUTXOs(codehash, "", 10, true, true)
	if err != nil {
		t.Fatalf("GetOrderbookUTXOs includeSpent: %v", err)
	}
	if len(allPage.Items) != 5 {
		t.Fatalf("expected 5 items, got %d", len(allPage.Items))
	}
	spentCount := 0
	for _, it := range allPage.Items {
		if it.SpentBy != nil {
			spentCount++
		}
	}
	if spentCount != 3 {
		t.Fatalf("expected 3 spent items, got %d", spentCount)
	}
}

func TestOrderbookReorgRollbackAndReset(t *testing.T) {
	logBuf := ResetGlobalOrderbookEventLogForTest(100)
	idx := newOrderbookTestIndexer(t)
	codehash := strings.Repeat("b", 40)
	scriptHex := strings.Repeat("51", 160)

	// Block 100 creates tx-keep:0; Block 101 creates tx-reorg:0 and spends tx-keep:0.
	writeOrderbookIncome(t, idx, obIncomeUpdate{Point: "tx-keep:0", Codehash: codehash, Amount: "1000", Height: "100", ScriptHex: scriptHex})
	writeOrderbookIncome(t, idx, obIncomeUpdate{Point: "tx-reorg:0", Codehash: codehash, Amount: "2000", Height: "101", ScriptHex: scriptHex})
	writeOrderbookSpend(t, idx, obSpendUpdate{Point: "tx-keep:0", Codehash: codehash, Spender: "tx-reorg", Height: "101"})

	beforeSeq := logBuf.Record(OrderbookEvent{Type: "spent", Codehash: codehash, TxID: "tx-keep", Vout: 0, SpentBy: "tx-reorg"})

	// Before rollback: tx-keep is spent, tx-reorg is live.
	pBefore, err := idx.GetOrderbookUTXOs(codehash, "", 10, false, false)
	if err != nil || len(pBefore.Items) != 1 || pBefore.Items[0].TxID != "tx-reorg" {
		t.Fatalf("before rollback = %+v err=%v", pBefore, err)
	}

	// Simulate DoDelete's orderbook rollback for block 101 + event reset.
	if err := idx.orderbookStore.BatchDelete([]string{obPointKeyPrefix + "tx-reorg:0"}); err != nil {
		t.Fatalf("delete point: %v", err)
	}
	if err := idx.orderbookStore.BatchDeleteByMap(map[string][]string{
		obIncomeKeyPrefix + codehash: {"tx-reorg:0@2000@101@" + scriptHex},
	}); err != nil {
		t.Fatalf("delete income: %v", err)
	}
	if err := idx.orderbookStore.BatchDeleteByMap(map[string][]string{
		obSpendKeyPrefix + codehash: {"tx-keep:0@tx-reorg@101"},
	}); err != nil {
		t.Fatalf("delete spend: %v", err)
	}
	TriggerOrderbookEventReset()

	// After rollback: tx-keep is unspent again, tx-reorg is gone, and pre-reorg cursor sees ResetRequired=true.
	pAfter, err := idx.GetOrderbookUTXOs(codehash, "", 10, false, false)
	if err != nil || len(pAfter.Items) != 1 || pAfter.Items[0].TxID != "tx-keep" {
		t.Fatalf("after rollback = %+v err=%v", pAfter, err)
	}
	evPage := logBuf.QueryAfter(beforeSeq, 10)
	if !evPage.ResetRequired {
		t.Fatalf("pre-reorg cursor must observe ResetRequired=true")
	}
}

