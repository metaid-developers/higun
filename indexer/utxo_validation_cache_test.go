package indexer

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

type countingBatchValidator struct {
	unspent     map[string]bool
	singleCalls atomic.Int64
	batchCalls  atomic.Int64
	batchItems  atomic.Int64
}

func (v *countingBatchValidator) IsUnspent(txID string, index uint32) (bool, error) {
	return v.ValidateUTXOContext(context.Background(), txID, index, "", 0)
}

func (v *countingBatchValidator) ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
	v.singleCalls.Add(1)
	key := fmt.Sprintf("%s:%d", txID, index)
	return v.unspent[key], nil
}

func (v *countingBatchValidator) ValidateUTXOsBatch(ctx context.Context, items []UTXOValidationItem) ([]bool, error) {
	v.batchCalls.Add(1)
	v.batchItems.Add(int64(len(items)))
	out := make([]bool, len(items))
	for i, it := range items {
		key := fmt.Sprintf("%s:%d", it.TxID, it.Index)
		out[i] = v.unspent[key]
	}
	return out, nil
}

func TestUTXOValidationCacheHitsAndInvalidation(t *testing.T) {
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

	addr := "1CacheValAddr1111111111111111111111"
	if err := addrStore.Set([]byte(addr), []byte("tx1@0@5000@100,tx2@0@2000@101")); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	idx := &UTXOIndexer{
		addressStore: addrStore,
		spendStore:   spendStore,
		patrolDrops:  newPatrolDropQueue(),
	}
	val := &countingBatchValidator{
		unspent: map[string]bool{
			"tx1:0": true,
			"tx2:0": false, // spent
		},
	}
	idx.SetConfirmedUTXOValidator(val, true, 4)
	idx.ConfigureUTXOValidationCache(UTXOValidationCacheConfig{
		CacheEnabled: true,
		MaxEntries:   100,
		UnspentTTLMS: 60000,
		SpentTTLMS:   600000,
	})

	// First call: 2 RPCs (tx1 unspent, tx2 spent).
	utxos, meta, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("first GetUTXOs: %v", err)
	}
	if len(utxos) != 1 || utxos[0].TxID != "tx1" {
		t.Fatalf("unexpected first utxos: %+v", utxos)
	}
	if meta.ValidationChecked != 2 || meta.ValidationCacheHits != 0 || val.singleCalls.Load() != 2 {
		t.Fatalf("unexpected first meta/calls: meta=%+v single=%d", meta, val.singleCalls.Load())
	}

	// Second call: 0 RPCs, 2 cache hits (both unspent tx1 and terminal spent tx2).
	utxos2, meta2, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("second GetUTXOs: %v", err)
	}
	if len(utxos2) != 1 || utxos2[0].TxID != "tx1" {
		t.Fatalf("unexpected second utxos: %+v", utxos2)
	}
	if meta2.ValidationChecked != 0 || meta2.ValidationCacheHits != 2 || val.singleCalls.Load() != 2 {
		t.Fatalf("expected 2 cache hits and 0 new RPCs, got meta=%+v single=%d", meta2, val.singleCalls.Load())
	}

	// Simulate tx1:0 being spent -> invalidate outpoint -> next call must re-check tx1:0 ONLY!
	val.unspent["tx1:0"] = false
	idx.InvalidateValidationOutPoint("tx1", 0)

	utxos3, meta3, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("third GetUTXOs: %v", err)
	}
	if len(utxos3) != 0 {
		t.Fatalf("expected 0 utxos after tx1:0 spent, got %+v", utxos3)
	}
	if meta3.ValidationChecked != 1 || meta3.ValidationCacheHits != 1 || val.singleCalls.Load() != 3 {
		t.Fatalf("expected 1 check + 1 hit after single outpoint invalidation, got meta=%+v single=%d", meta3, val.singleCalls.Load())
	}

	// Simulate reorg: InvalidateAllValidationCache resurrects tx2:0 cleanly.
	val.unspent["tx2:0"] = true
	idx.InvalidateAllValidationCache()
	utxos4, meta4, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("fourth GetUTXOs: %v", err)
	}
	if len(utxos4) != 1 || utxos4[0].TxID != "tx2" {
		t.Fatalf("expected tx2 resurrected after reorg invalidation, got %+v", utxos4)
	}
	if meta4.ValidationChecked != 2 || meta4.ValidationCacheHits != 0 {
		t.Fatalf("expected 2 checks after full invalidation, got meta=%+v", meta4)
	}
}

func TestUTXOValidationBudgetCapAndBatchRPC(t *testing.T) {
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

	addr := "1BudgetBatchAddr1111111111111111111"
	val := &countingBatchValidator{unspent: make(map[string]bool)}
	var row string
	for i := 0; i < 25; i++ {
		txid := fmt.Sprintf("tx%02d", i)
		if i > 0 {
			row += ","
		}
		row += fmt.Sprintf("%s@0@5000@%d", txid, 100+i)
		val.unspent[txid+":0"] = (i != 2) // tx02 is stale
	}
	if err := addrStore.Set([]byte(addr), []byte(row)); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	idx := &UTXOIndexer{
		addressStore: addrStore,
		spendStore:   spendStore,
		patrolDrops:  newPatrolDropQueue(),
	}
	idx.SetConfirmedUTXOValidator(val, true, 4)
	idx.ConfigureUTXOValidationCache(UTXOValidationCacheConfig{
		CacheEnabled:  true,
		MaxEntries:    1000,
		UnspentTTLMS:  60000,
		SpentTTLMS:    600000,
		MaxPerRequest: 15, // cap at 15 uncached RPCs per request
		RPCBatchSize:  10, // batch size 10 => 2 batch calls (10 + 5)
	})

	utxos, meta, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("first GetUTXOs: %v", err)
	}
	if meta.ValidationChecked != 15 || meta.ValidationSkipped != 10 || meta.ValidationCacheHits != 0 {
		t.Fatalf("unexpected first meta: %+v", meta)
	}
	if val.batchCalls.Load() != 2 || val.singleCalls.Load() != 0 {
		t.Fatalf("expected 2 batch calls and 0 single calls, got batch=%d single=%d", val.batchCalls.Load(), val.singleCalls.Load())
	}
	// Either 24 (if tx02 was in first 15) or 25 (if tx02 was skipped). Map iteration order is random,
	// so check consistent length: 25 - dropped.
	if len(utxos) != 24 && len(utxos) != 25 {
		t.Fatalf("unexpected utxo count: %d", len(utxos))
	}

	// Second request: the first 15 are now cached (0 budget used!), so the remaining 10 fit in 1 batch call!
	utxos2, meta2, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("second GetUTXOs: %v", err)
	}
	if meta2.ValidationCacheHits != 15 || meta2.ValidationChecked != 10 || meta2.ValidationSkipped != 0 {
		t.Fatalf("expected 15 cache hits + 10 checked + 0 skipped on 2nd call, got %+v", meta2)
	}
	if val.batchCalls.Load() != 3 {
		t.Fatalf("expected 3 total batch calls, got %d", val.batchCalls.Load())
	}
	// Now all 25 have been validated, so tx02 MUST be dropped -> exactly 24 remain!
	if len(utxos2) != 24 {
		t.Fatalf("expected 24 live utxos after full validation, got %d", len(utxos2))
	}
	stats := idx.UTXOValidationStats()
	if stats.RPCCallsTotal != 3 || stats.SkippedTotal != 10 || stats.CacheEntries != 25 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}
