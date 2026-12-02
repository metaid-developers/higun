package indexer

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

type blockingDetailValidator struct {
	calls   atomic.Int64
	started chan struct{}
	release chan struct{}
	unspent map[string]bool
}

func (v *blockingDetailValidator) IsUnspent(txID string, index uint32) (bool, error) {
	return v.ValidateUTXOContext(context.Background(), txID, index, "", 0)
}

func (v *blockingDetailValidator) ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
	v.calls.Add(1)
	if v.started != nil {
		select {
		case v.started <- struct{}{}:
		default:
		}
	}
	if v.release != nil {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-v.release:
		}
	}
	if v.unspent != nil {
		key := fmt.Sprintf("%s:%d", txID, index)
		if ok, exists := v.unspent[key]; exists {
			return ok, nil
		}
	}
	return true, nil
}

func newQueryGuardTestIndexer(t *testing.T) *UTXOIndexer {
	t.Helper()
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		Chain:           config.ChainMVC,
		MemUTXOMaxCount: 1000,
	}
	t.Cleanup(func() {
		config.GlobalConfig = prevCfg
	})

	dataDir := t.TempDir()
	params := config.IndexerParams{}
	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore income: %v", err)
	}
	t.Cleanup(func() { _ = addressStore.Close() })

	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore spend: %v", err)
	}
	t.Cleanup(func() { _ = spendStore.Close() })

	return NewUTXOIndexer(params, nil, addressStore, nil, spendStore)
}

func TestAddressQuerySingleflightCoalescesAndClonesUTXOs(t *testing.T) {
	idx := newQueryGuardTestIndexer(t)
	addr := "1CoalesceAddr"
	if err := idx.addressStore.Set([]byte(addr), []byte("tx-live@0@5000@1700000000,tx-stale@1@6000@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	val := &blockingDetailValidator{
		started: make(chan struct{}, 10),
		release: make(chan struct{}),
		unspent: map[string]bool{
			"tx-live:0":  true,
			"tx-stale:1": false,
		},
	}
	idx.SetConfirmedUTXOValidator(val, true, 2)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          2000,
		CacheMaxEntries:     64,
		CacheMaxBytes:       1 << 20,
	})

	const concurrency = 50
	var wg sync.WaitGroup
	results := make([][]UTXO, concurrency)
	errs := make([]error, concurrency)
	coalescedCount := atomic.Int64{}

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			utxos, meta, err := idx.GetUTXOsWithMeta(context.Background(), addr)
			results[slot] = utxos
			errs[slot] = err
			if meta.Coalesced {
				coalescedCount.Add(1)
			}
		}(i)
	}

	// Wait until the singleflight leader enters validation, then let all 50 join.
	<-val.started
	time.Sleep(40 * time.Millisecond)
	close(val.release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d error: %v", i, err)
		}
		if len(results[i]) != 1 || results[i][0].TxID != "tx-live" {
			t.Fatalf("caller %d unexpected result: %+v", i, results[i])
		}
	}

	// Validator must have checked each of the 2 confirmed UTXOs only once.
	if got := val.calls.Load(); got != 2 {
		t.Fatalf("validator calls = %d, want 2 (1 coalesced flight)", got)
	}
	if coalescedCount.Load() == 0 {
		t.Fatalf("expected coalesced callers > 0")
	}

	// Side effect recordValidatorDrops should only have recorded the drop once.
	if idx.patrolDrops != nil {
		idx.patrolDrops.mu.Lock()
		nEntries := len(idx.patrolDrops.entries)
		idx.patrolDrops.mu.Unlock()
		if nEntries != 1 {
			t.Fatalf("unexpected patrol drops entry count: %d, want 1", nEntries)
		}
	}

	// Mutating one caller's returned slice must not corrupt cached/future copies.
	results[0][0].TxID = "mutated-by-caller"
	again, meta, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("cached GetUTXOsWithMeta: %v", err)
	}
	if !meta.CacheHit {
		t.Fatalf("expected cache hit on follow-up call")
	}
	if len(again) != 1 || again[0].TxID != "tx-live" {
		t.Fatalf("cache was mutated by caller: %+v", again)
	}
}

func TestAddressQueryBalanceKeyIncludesDustThreshold(t *testing.T) {
	idx := newQueryGuardTestIndexer(t)
	addr := "1DustAddr"
	if err := idx.addressStore.Set([]byte(addr), []byte("tx-1@0@700@1700000000,tx-2@0@5000@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          2000,
	})

	b1, m1, err := idx.GetBalanceWithMeta(context.Background(), addr, 600)
	if err != nil {
		t.Fatalf("GetBalance 600: %v", err)
	}
	if m1.CacheHit || b1.UnsafeFeeSatoshi != 0 {
		t.Fatalf("unexpected b1=%+v m1=%+v", b1, m1)
	}

	b2, m2, err := idx.GetBalanceWithMeta(context.Background(), addr, 1000)
	if err != nil {
		t.Fatalf("GetBalance 1000: %v", err)
	}
	if m2.CacheHit || b2.UnsafeFeeSatoshi != 700 {
		t.Fatalf("expected separate cache entry for unsafeValue=1000, got b2=%+v m2=%+v", b2, m2)
	}

	b3, m3, err := idx.GetBalanceWithMeta(context.Background(), addr, 1000)
	if err != nil {
		t.Fatalf("GetBalance 1000 cached: %v", err)
	}
	if !m3.CacheHit || b3.UnsafeFeeSatoshi != 700 {
		t.Fatalf("expected cache hit for unsafeValue=1000, got b3=%+v m3=%+v", b3, m3)
	}
}

func TestAddressQueryCacheImmediateInvalidationOnZeroConfSpend(t *testing.T) {
	idx := newQueryGuardTestIndexer(t)
	addr := "1ZeroConfAddr"
	if err := idx.addressStore.Set([]byte(addr), []byte("tx-conf@0@10000@1700000000")); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	mp := &stubMempoolManager{
		income: map[string]string{},
		spend:  map[string]string{},
	}
	idx.SetMempoolManager(mp)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          5000, // 5s TTL
	})

	// Prime caches for both /utxos and /balance.
	utxos, _, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil || len(utxos) != 1 {
		t.Fatalf("initial GetUTXOs: utxos=%+v err=%v", utxos, err)
	}
	bal, _, err := idx.GetBalanceWithMeta(context.Background(), addr, 600)
	if err != nil || bal.BalanceSatoshi != 10000 {
		t.Fatalf("initial GetBalance: bal=%+v err=%v", bal, err)
	}

	// Simulate 0-conf spend arriving in mempool + invalidation hook.
	mp.spend[addr+"_tx-conf:0_1700000050"] = "tx-spend-0conf"
	idx.InvalidateAddressQueryCache(addr)

	// Immediately query within TTL: 0-conf spend MUST be visible!
	utxosAfter, mU, err := idx.GetUTXOsWithMeta(context.Background(), addr)
	if err != nil {
		t.Fatalf("post-spend GetUTXOs: %v", err)
	}
	if mU.CacheHit || len(utxosAfter) != 0 {
		t.Fatalf("0-conf spend must be immediately visible in /utxos, got len=%d cacheHit=%v", len(utxosAfter), mU.CacheHit)
	}

	balAfter, mB, err := idx.GetBalanceWithMeta(context.Background(), addr, 600)
	if err != nil {
		t.Fatalf("post-spend GetBalance: %v", err)
	}
	if mB.CacheHit || balAfter.BalanceSatoshi != 0 || balAfter.MempoolSpend != 10000 {
		t.Fatalf("0-conf spend must be immediately visible in /balance, got bal=%+v cacheHit=%v", balAfter, mB.CacheHit)
	}
}

func TestAddressQueryInFlightInvalidationPreventsStaleCacheFill(t *testing.T) {
	guard := NewAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          5000,
	})
	addr := "1InFlightAddr"
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = guard.Do(context.Background(), "balance:"+addr+":600", addr, estimateBalanceBytes, func(ctx context.Context) (any, AddressQueryMeta, error) {
			close(started)
			<-release
			return Balance{BalanceSatoshi: 1000}, AddressQueryMeta{}, nil
		})
	}()

	<-started
	// Invalidate while flight 1 is still in progress.
	guard.InvalidateAddress(addr)

	// A new caller arriving after invalidation must start a fresh flight (not join flight 1).
	val2, meta2, err := guard.Do(context.Background(), "balance:"+addr+":600", addr, estimateBalanceBytes, func(ctx context.Context) (any, AddressQueryMeta, error) {
		return Balance{BalanceSatoshi: 500}, AddressQueryMeta{}, nil
	})
	if err != nil {
		t.Fatalf("flight 2 err: %v", err)
	}
	if meta2.Coalesced || val2.(Balance).BalanceSatoshi != 500 {
		t.Fatalf("expected fresh flight 2 with 500, got val=%+v meta=%+v", val2, meta2)
	}

	// Now let stale flight 1 complete; it must NOT overwrite cache with 1000.
	close(release)
	wg.Wait()

	val3, meta3, err := guard.Do(context.Background(), "balance:"+addr+":600", addr, estimateBalanceBytes, func(ctx context.Context) (any, AddressQueryMeta, error) {
		t.Fatalf("should have hit cache with 500")
		return nil, AddressQueryMeta{}, nil
	})
	if err != nil {
		t.Fatalf("cache check err: %v", err)
	}
	if !meta3.CacheHit || val3.(Balance).BalanceSatoshi != 500 {
		t.Fatalf("stale flight overwrote cache! got val=%+v meta=%+v", val3, meta3)
	}
}

func TestAddressQueryCacheLRUEvictionByEntriesAndBytes(t *testing.T) {
	c := newQueryResultCache(5*time.Second, 2, 500)
	c.set("k1", "a1", "v1", AddressQueryMeta{}, 200)
	c.set("k2", "a2", "v2", AddressQueryMeta{}, 200)
	// Touch k1 so k2 becomes LRU.
	if _, _, ok := c.get("k1"); !ok {
		t.Fatalf("expected k1 hit")
	}
	// Adding k3 (200 bytes) exceeds maxEntries=2 and maxBytes=500 -> evicts k2.
	c.set("k3", "a3", "v3", AddressQueryMeta{}, 200)
	if _, _, ok := c.get("k2"); ok {
		t.Fatalf("expected k2 evicted")
	}
	if _, _, ok := c.get("k1"); !ok {
		t.Fatalf("expected k1 retained")
	}
	if _, _, ok := c.get("k3"); !ok {
		t.Fatalf("expected k3 retained")
	}
	// Oversized entry (> maxBytes) is silently skipped without panicking.
	c.set("huge", "a4", "vhuge", AddressQueryMeta{}, 1000)
	if _, _, ok := c.get("huge"); ok {
		t.Fatalf("oversized entry should not be cached")
	}
}

func TestAddressQueryHeavyLimiterCapsAndBypassesLightQueries(t *testing.T) {
	idx := newQueryGuardTestIndexer(t)

	// Build 3 heavy addresses (> 1024 bytes each) and 1 light address (< 200 bytes).
	heavyRow := strings.Repeat(",aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@0@5000@1700000000", 20)
	for i := 1; i <= 3; i++ {
		addr := fmt.Sprintf("1HeavyAddr%d", i)
		if err := idx.addressStore.Set([]byte(addr), []byte(heavyRow)); err != nil {
			t.Fatalf("seed heavy %d: %v", i, err)
		}
	}
	lightAddr := "1LightAddr"
	if err := idx.addressStore.Set([]byte(lightAddr), []byte("tx-light@0@5000@1700000000")); err != nil {
		t.Fatalf("seed light: %v", err)
	}

	started := make(chan struct{}, 10)
	release := make(chan struct{})
	val := &blockingDetailValidator{
		started: started,
		release: release,
	}
	// Only block heavy addresses inside validator; light address returns immediately.
	idx.SetConfirmedUTXOValidator(&selectiveBlockingValidator{
		blockPrefix: "1HeavyAddr",
		started:     started,
		release:     release,
	}, true, 1)
	_ = val

	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled:    true,
		HeavyRowThresholdBytes: 1024,
		HeavyMaxConcurrency:    2,
		HeavyMaxWaitMS:         120,
		RetryAfterSeconds:      3,
	})

	var wg sync.WaitGroup
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _, _ = idx.GetUTXOsWithMeta(context.Background(), fmt.Sprintf("1HeavyAddr%d", n))
		}(i)
	}
	// Wait until both heavy slots are occupied.
	<-started
	<-started

	// Light query must bypass heavy limiter immediately.
	lightStart := time.Now()
	lightUTXOs, lightMeta, err := idx.GetUTXOsWithMeta(context.Background(), lightAddr)
	if err != nil {
		t.Fatalf("light query failed while heavy saturated: %v", err)
	}
	if lightMeta.Heavy || len(lightUTXOs) != 1 {
		t.Fatalf("unexpected light result: meta=%+v len=%d", lightMeta, len(lightUTXOs))
	}
	if time.Since(lightStart) > 200*time.Millisecond {
		t.Fatalf("light query blocked by heavy limiter: %v", time.Since(lightStart))
	}

	// 3rd distinct heavy address must time out with ErrHeavyQueryBusy.
	_, _, err = idx.GetUTXOsWithMeta(context.Background(), "1HeavyAddr3")
	if !errors.Is(err, ErrHeavyQueryBusy) {
		t.Fatalf("3rd heavy query err = %v, want ErrHeavyQueryBusy", err)
	}
	if st := idx.AddressQueryStats(); st.HeavyRejectedTotal != 1 {
		t.Fatalf("HeavyRejectedTotal = %d, want 1", st.HeavyRejectedTotal)
	}

	close(release)
	wg.Wait()
}

type selectiveBlockingValidator struct {
	blockPrefix string
	started     chan struct{}
	release     chan struct{}
}

func (v *selectiveBlockingValidator) IsUnspent(txID string, index uint32) (bool, error) {
	return true, nil
}

func (v *selectiveBlockingValidator) ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
	if strings.HasPrefix(address, v.blockPrefix) {
		select {
		case v.started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-v.release:
			return true, nil
		}
	}
	return true, nil
}

func TestAddressQueryContextCancellationReleasesGoroutines(t *testing.T) {
	idx := newQueryGuardTestIndexer(t)
	addr := "1CancelAddr"
	if err := idx.addressStore.Set([]byte(addr), []byte("tx-1@0@5000@1700000000,tx-2@0@6000@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	idx.SetConfirmedUTXOValidator(&blockingDetailValidator{
		started: started,
		release: release,
	}, true, 2)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
	})

	baseGoroutines := runtime.NumGoroutine()

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)

	go func() {
		_, _, err := idx.GetUTXOsWithMeta(ctx1, addr)
		errCh1 <- err
	}()
	<-started
	go func() {
		_, _, err := idx.GetUTXOsWithMeta(ctx2, addr)
		errCh2 <- err
	}()
	time.Sleep(30 * time.Millisecond)

	// Cancel only caller 1: caller 1 must return context.Canceled immediately while
	// leader keeps running for caller 2.
	cancel1()
	select {
	case err := <-errCh1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("caller 1 did not cancel promptly")
	}

	// Now cancel caller 2 (last waiter): leader context must cancel and release goroutines within 1s.
	cancel2()
	select {
	case err := <-errCh2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 2 err = %v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("caller 2 did not cancel promptly")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutines did not return to baseline: before=%d after=%d", baseGoroutines, runtime.NumGoroutine())
}
