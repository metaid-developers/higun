package indexer

import (
	"context"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func TestFlatCompactSetAndFallbackEdgeCases(t *testing.T) {
	txLower := strings.Repeat("a", 64)
	txUpper := strings.Repeat("A", 64)

	set := newOutpointSet(4) // forces multiple grows
	for i := 0; i < 64; i++ {
		txid := makeHexTxID(i)
		if set.hasBytes([]byte(txid), []byte("0")) {
			t.Fatalf("unexpected hit before insert for %s", txid)
		}
		set.addBytes([]byte(txid), []byte("0"))
		if !set.hasBytes([]byte(txid), []byte("0")) {
			t.Fatalf("expected hit after insert for %s", txid)
		}
	}

	// Lowercase hex uses compact set; uppercase hex uses fallback (case-sensitive match).
	set.addBytes([]byte(txLower), []byte("1"))
	if !set.hasBytes([]byte(txLower), []byte("1")) {
		t.Fatalf("expected lowercase hex hit")
	}
	if set.hasBytes([]byte(txUpper), []byte("1")) {
		t.Fatalf("uppercase hex must not collide with lowercase hex")
	}
	set.addBytes([]byte(txUpper), []byte("1"))
	if !set.hasBytes([]byte(txUpper), []byte("1")) {
		t.Fatalf("expected uppercase hex fallback hit")
	}

	// Non-canonical vout "01" must not collide with canonical "1".
	if set.hasBytes([]byte(txLower), []byte("01")) {
		t.Fatalf("leading-zero vout '01' must not match '1'")
	}
	set.addBytes([]byte(txLower), []byte("01"))
	if !set.hasBytes([]byte(txLower), []byte("01")) {
		t.Fatalf("expected leading-zero vout fallback hit")
	}
}

func makeHexTxID(n int) string {
	const hexDigits = "0123456789abcdef"
	var b [64]byte
	for i := range b {
		b[i] = '0'
	}
	v := uint64(n + 1)
	for i := 63; i >= 0 && v > 0; i-- {
		b[i] = hexDigits[v&0xf]
		v >>= 4
	}
	return string(b[:])
}

func TestStreamingParsersPreserveMempoolSpendAndHistorySemantics(t *testing.T) {
	addrStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeIncome, 1)
	if err != nil {
		t.Fatalf("new addressStore: %v", err)
	}
	defer addrStore.Close()
	spendStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("new spendStore: %v", err)
	}
	defer spendStore.Close()

	addr := "1StreamSemanticsAddr11111111111111"
	tx1 := makeHexTxID(1)
	tx2 := makeHexTxID(2)
	tx3 := makeHexTxID(3)
	txSpendConf := makeHexTxID(10)
	txMemInc := makeHexTxID(20)
	txMemSpend := makeHexTxID(21)

	// tx1:0 (5000, confirmed live), tx2:0 (3000, confirmed spent), tx3:0 (500, dust live), duplicate tx1:0
	incomeVal := tx1 + "@0@5000@1700000001," + tx2 + "@0@3000@1700000002," + tx3 + "@0@500@1700000003," + tx1 + "@0@5000@1700000001"
	spendVal := tx2 + ":0@1700000010@" + txSpendConf
	if err := addrStore.Set([]byte(addr), []byte(incomeVal)); err != nil {
		t.Fatalf("set income: %v", err)
	}
	if err := spendStore.Set([]byte(addr), []byte(spendVal)); err != nil {
		t.Fatalf("set spend: %v", err)
	}

	mp := &stubMempoolManager{
		income: map[string]string{
			addr + "_" + txMemInc + ":0_1700000020": "7000",
		},
		spend: map[string]string{
			addr + "_" + tx1 + ":0_1700000021": txMemSpend,
		},
	}

	idx := &UTXOIndexer{
		addressStore: addrStore,
		spendStore:   spendStore,
		patrolDrops:  newPatrolDropQueue(),
	}
	idx.SetMempoolManager(mp)

	// Balance: confirmed = 5000+500 = 5500, mempoolIncome = 7000, mempoolSpend = 5000 => net 7500, unsafeFee = 500
	bal, _, err := idx.GetBalanceWithMeta(context.Background(), addr, 600)
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if bal.ConfirmedBalanceSatoshi != 5500 || bal.MempoolIncome != 7000 || bal.MempoolSpend != 5000 || bal.BalanceSatoshi != 7500 || bal.UnsafeFeeSatoshi != 500 || bal.UTXOCount != 2 {
		t.Fatalf("unexpected balance: %+v", bal)
	}

	// UTXOs: tx1:0 spent in mempool, tx2:0 spent confirmed, tx3:0 <= 1000 dust -> only txMemInc:0 remains!
	utxos, _, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("GetUTXOs: %v", err)
	}
	if len(utxos) != 1 || utxos[0].TxID != txMemInc || utxos[0].Index != "0" || utxos[0].Amount != 7000 || !utxos[0].IsMempool {
		t.Fatalf("unexpected utxos: %+v", utxos)
	}

	// History: tx1, tx2, tx3, txSpendConf (confirmed) + txMemInc, txMemSpend (mempool) = 6 txs
	hist, total, _, err := idx.GetHistoryUTXOsWithMeta(context.Background(), addr, "1", "20", "", "desc")
	if err != nil {
		t.Fatalf("GetHistoryUTXOs: %v", err)
	}
	if total != 6 || len(hist) != 6 {
		t.Fatalf("expected 6 history txs, got total=%d len=%d (%+v)", total, len(hist), hist)
	}
}
