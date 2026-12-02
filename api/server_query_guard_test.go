package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/mempool"
	"github.com/metaid/utxo_indexer/storage"
)

type apiBlockingValidator struct {
	started chan struct{}
	release chan struct{}
}

func (v *apiBlockingValidator) IsUnspent(txID string, index uint32) (bool, error) {
	return true, nil
}

func (v *apiBlockingValidator) ValidateUTXOContext(ctx context.Context, txID string, index uint32, address string, amount uint64) (bool, error) {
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

func TestServerHeavyQueryReturns429WithRetryAfter(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		Chain:           config.ChainMVC,
		MemUTXOMaxCount: 1000,
		AddressQuery: config.AddressQueryConfig{
			SingleflightEnabled:    true,
			HeavyRowThresholdBytes: 512,
			HeavyMaxConcurrency:    1,
			HeavyMaxWaitMS:         100,
			RetryAfterSeconds:      4,
		},
	}
	t.Cleanup(func() { config.GlobalConfig = prevCfg })

	dataDir := t.TempDir()
	params := config.IndexerParams{}
	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, 1)
	if err != nil {
		t.Fatalf("addressStore: %v", err)
	}
	t.Cleanup(func() { _ = addressStore.Close() })
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("spendStore: %v", err)
	}
	t.Cleanup(func() { _ = spendStore.Close() })

	heavyRow := strings.Repeat(",bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb@0@5000@1700000000", 12)
	_ = addressStore.Set([]byte("1HeavyA"), []byte(heavyRow))
	_ = addressStore.Set([]byte("1HeavyB"), []byte(heavyRow))

	idx := indexer.NewUTXOIndexer(params, nil, addressStore, nil, spendStore)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	idx.SetConfirmedUTXOValidator(&apiBlockingValidator{started: started, release: release}, true, 1)
	idx.ConfigureAddressQueryGuard(config.GlobalConfig.AddressQuery)

	srv := NewServer(idx, nil, make(chan struct{}))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/utxos?address=1HeavyA", nil)
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, req)
	}()

	<-started

	reqB := httptest.NewRequest(http.MethodGet, "/utxos?address=1HeavyB", nil)
	wB := httptest.NewRecorder()
	srv.Router.ServeHTTP(wB, reqB)

	close(release)
	wg.Wait()

	if wB.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (body=%s)", wB.Code, wB.Body.String())
	}
	if got := wB.Header().Get("Retry-After"); got != "4" {
		t.Fatalf("Retry-After = %q, want %q", got, "4")
	}
}

func TestServerMempoolHookInvalidatesCachedAddressImmediately(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		Chain:           config.ChainMVC,
		MemUTXOMaxCount: 1000,
		RPC:             config.RPCConfig{Chain: config.ChainMVC},
	}
	t.Cleanup(func() { config.GlobalConfig = prevCfg })

	dataDir := t.TempDir()
	params := config.IndexerParams{}
	utxoStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeUTXO, 1)
	if err != nil {
		t.Fatalf("utxoStore: %v", err)
	}
	t.Cleanup(func() { _ = utxoStore.Close() })
	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, 1)
	if err != nil {
		t.Fatalf("addressStore: %v", err)
	}
	t.Cleanup(func() { _ = addressStore.Close() })
	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		t.Fatalf("spendStore: %v", err)
	}
	t.Cleanup(func() { _ = spendStore.Close() })

	addr := "1ZeroConfHTTP"
	_ = addressStore.Set([]byte(addr), []byte("tx-http-1@0@9000@1700000000"))

	mp := mempool.NewMempoolManager(dataDir, utxoStore, nil, &chaincfg.MainNetParams, nil)
	if mp == nil {
		t.Fatalf("NewMempoolManager returned nil")
	}
	t.Cleanup(func() { mp.Stop() })

	idx := indexer.NewUTXOIndexer(params, utxoStore, addressStore, nil, spendStore)
	idx.SetMempoolManager(mp)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          5000,
	})

	srv := NewServer(idx, nil, make(chan struct{}))
	srv.SetMempoolManager(mp, nil)

	// 1. Prime cache via GET /balance.
	w1 := httptest.NewRecorder()
	srv.Router.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/balance?address="+addr, nil))
	if w1.Code != http.StatusOK {
		t.Fatalf("first balance status = %d", w1.Code)
	}
	var b1 indexer.Balance
	if err := json.Unmarshal(w1.Body.Bytes(), &b1); err != nil {
		t.Fatalf("unmarshal b1: %v", err)
	}
	if b1.BalanceSatoshi != 9000 {
		t.Fatalf("b1 balance = %d, want 9000", b1.BalanceSatoshi)
	}

	// 2. Write a mempool spend directly and delete via BatchDeleteIncom or RebuildMempool to verify hook wiring,
	// or add a spend record and invoke BatchDeleteSpend; even simpler, test RebuildMempool invalidates immediately.
	if err := mp.MempoolSpendDB.AddMempolRecord(addr+"_tx-http-1:0_1700000100", []byte("spendtx")); err != nil {
		t.Fatalf("add spend: %v", err)
	}
	// Simulate mempool spend hook firing via BatchDeleteSpend on a dummy key for same address (triggers notifyAddressKeys).
	if err := mp.BatchDeleteSpend([]string{addr + "_nonexistent:0_"}); err != nil {
		t.Fatalf("BatchDeleteSpend: %v", err)
	}

	// 3. Query again immediately (well within 5s TTL): must reflect 0 balance!
	w2 := httptest.NewRecorder()
	srv.Router.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/balance?address="+addr, nil))
	if w2.Code != http.StatusOK {
		t.Fatalf("second balance status = %d", w2.Code)
	}
	var b2 indexer.Balance
	if err := json.Unmarshal(w2.Body.Bytes(), &b2); err != nil {
		t.Fatalf("unmarshal b2: %v", err)
	}
	if b2.BalanceSatoshi != 0 || b2.MempoolSpend != 9000 {
		t.Fatalf("expected 0-conf spend immediately reflected, got %+v", b2)
	}
	_ = time.Now()
}

type stubBudgetValidator struct{}

func (v *stubBudgetValidator) IsUnspent(txID string, index uint32) (bool, error) {
	return true, nil
}

func TestServerUTXOsReturnsValidationTruncatedHeaders(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	defer func() { config.GlobalConfig = prevCfg }()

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

	addr := "1TruncatedHeaderAddr111111111111111"
	if err := addrStore.Set([]byte(addr), []byte("tx1@0@5000@1,tx2@0@5000@2,tx3@0@5000@3,tx4@0@5000@4,tx5@0@5000@5")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	idx := indexer.NewUTXOIndexer(config.IndexerParams{}, nil, addrStore, nil, spendStore)
	idx.SetConfirmedUTXOValidator(&stubBudgetValidator{}, true, 2)
	idx.ConfigureUTXOValidationCache(indexer.UTXOValidationCacheConfig{
		CacheEnabled:  false,
		MaxPerRequest: 2,
	})

	srv := NewServer(idx, nil, make(chan struct{}))
	req := httptest.NewRequest(http.MethodGet, "/utxos?address="+addr, nil)
	rec := httptest.NewRecorder()
	srv.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-UTXO-Validation-Truncated") != "true" {
		t.Fatalf("expected X-UTXO-Validation-Truncated=true, got %q", rec.Header().Get("X-UTXO-Validation-Truncated"))
	}
	if rec.Header().Get("X-UTXO-Validation-Checked") != "2" || rec.Header().Get("X-UTXO-Validation-Skipped") != "3" {
		t.Fatalf("unexpected validation headers: checked=%q skipped=%q", rec.Header().Get("X-UTXO-Validation-Checked"), rec.Header().Get("X-UTXO-Validation-Skipped"))
	}
}

func TestServerGracefulShutdownDrainsInFlightRequest(t *testing.T) {
	srv := NewServer(nil, nil, make(chan struct{}))
	srv.ConfigureHTTPServer(config.APIServerConfig{
		ReadHeaderTimeoutSeconds: 5,
		ReadTimeoutSeconds:       15,
		WriteTimeoutSeconds:      60,
		IdleTimeoutSeconds:       60,
		ShutdownTimeoutSeconds:   5,
	})

	started := make(chan struct{})
	release := make(chan struct{})
	srv.Router.GET("/slow-test-drain", func(c *gin.Context) {
		close(started)
		<-release
		c.String(http.StatusOK, "drained")
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.StartWithListener(ln)
	}()

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow-test-drain")
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	<-started

	// Trigger graceful shutdown while request is in flight.
	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- srv.Shutdown(ctx)
	}()

	// Give Shutdown a brief moment to stop accepting new connections;
	// it MUST NOT return before the in-flight handler finishes.
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before in-flight request finished: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Release handler; both request and Shutdown should complete cleanly.
	close(release)

	select {
	case err := <-errCh:
		t.Fatalf("in-flight HTTP request failed: %v", err)
	case resp := <-respCh:
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 from drained request, got %d", resp.StatusCode)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight request response")
	}

	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("StartWithListener returned unexpected error after graceful shutdown: %v", err)
	}
}

func TestServerAccessLogEmitsStructuredJSONWithOptionalHash(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	defer func() { config.GlobalConfig = prevCfg }()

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

	addr := "1AccessLogTestAddr11111111111111111"
	if err := addrStore.Set([]byte(addr), []byte("tx1@0@5000@1700000001")); err != nil {
		t.Fatalf("seed income: %v", err)
	}
	idx := indexer.NewUTXOIndexer(config.IndexerParams{}, nil, addrStore, nil, spendStore)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled: true,
		CacheTTLMS:          3000,
	})

	srv := NewServer(idx, nil, make(chan struct{}))
	var logBuf bytes.Buffer
	srv.SetAccessLogWriter(&logBuf)

	// Disabled by default -> no output.
	req0 := httptest.NewRequest(http.MethodGet, "/balance?address="+addr, nil)
	rec0 := httptest.NewRecorder()
	srv.Router.ServeHTTP(rec0, req0)
	if logBuf.Len() != 0 {
		t.Fatalf("expected zero access log output when disabled, got %q", logBuf.String())
	}

	// Enable with hashed address -> cache hit on 2nd call, structured JSON with metadata.
	srv.ConfigureHTTPServer(config.APIServerConfig{
		AccessLogEnabled:     true,
		AccessLogHashAddress: true,
	})
	req1 := httptest.NewRequest(http.MethodGet, "/balance?address="+addr, nil)
	rec1 := httptest.NewRecorder()
	srv.Router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec1.Code)
	}
	var entry accessLogEntry
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal access log %q: %v", logBuf.String(), err)
	}
	if entry.Route != "/balance" || entry.Status != http.StatusOK || !entry.CacheHit || entry.ResultCount != 1 {
		t.Fatalf("unexpected access log entry: %+v", entry)
	}
	if !strings.HasPrefix(entry.Address, "sha256:") || strings.Contains(entry.Address, addr) {
		t.Fatalf("expected hashed address in access log, got %q", entry.Address)
	}
}

func TestServerFiftyConcurrentMegaAddressQueriesCoalesceAndProtectLightQueries(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{}
	defer func() { config.GlobalConfig = prevCfg }()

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

	// Seed a multi-megabyte heavy address (~2.5 MB combined rows) and a tiny light address.
	heavyAddr := "1HeavyLoadTestAddr11111111111111111"
	lightAddr := "1LightLoadTestAddr11111111111111111"
	var incBuf, spBuf strings.Builder
	const totalItems = 20000
	const spentItems = 15000
	for k := 0; k < totalItems; k++ {
		txid := fmt.Sprintf("%064x", k+1)
		if k > 0 {
			incBuf.WriteByte(',')
		}
		incBuf.WriteString(txid)
		incBuf.WriteString("@0@5000@1700000000")
		if k < spentItems {
			if k > 0 {
				spBuf.WriteByte(',')
			}
			spBuf.WriteString(txid)
			spBuf.WriteString(":0@1700000100@")
			spBuf.WriteString(fmt.Sprintf("%064x", 100000+k))
		}
	}
	if err := addrStore.Set([]byte(heavyAddr), []byte(incBuf.String())); err != nil {
		t.Fatalf("seed heavy income: %v", err)
	}
	if err := spendStore.Set([]byte(heavyAddr), []byte(spBuf.String())); err != nil {
		t.Fatalf("seed heavy spend: %v", err)
	}
	if err := addrStore.Set([]byte(lightAddr), []byte(fmt.Sprintf("%064x@0@9000@1700000001", 999999))); err != nil {
		t.Fatalf("seed light income: %v", err)
	}

	idx := indexer.NewUTXOIndexer(config.IndexerParams{}, nil, addrStore, nil, spendStore)
	idx.ConfigureAddressQueryGuard(config.AddressQueryConfig{
		SingleflightEnabled:    true,
		CacheTTLMS:             3000,
		CacheMaxEntries:        128,
		CacheMaxBytes:          64 << 20,
		HeavyRowThresholdBytes: 512 << 10, // 512 KiB
		HeavyMaxConcurrency:    2,
		HeavyMaxWaitMS:         2000,
		RetryAfterSeconds:      2,
	})

	srv := NewServer(idx, nil, make(chan struct{}))

	// Fire 50 concurrent /utxos + 50 concurrent /balance on heavyAddr + 10 concurrent light queries!
	const nHeavyEach = 50
	const nLight = 10
	var wg sync.WaitGroup
	errCh := make(chan error, nHeavyEach*2+nLight)
	startGate := make(chan struct{})

	for i := 0; i < nHeavyEach; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startGate
			req := httptest.NewRequest(http.MethodGet, "/utxos?address="+heavyAddr, nil)
			rec := httptest.NewRecorder()
			srv.Router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("/utxos status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var body struct {
				Count int `json:"count"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				errCh <- fmt.Errorf("/utxos decode: %w", err)
				return
			}
			if body.Count != totalItems-spentItems {
				errCh <- fmt.Errorf("/utxos count=%d want=%d", body.Count, totalItems-spentItems)
			}
		}()
		go func() {
			defer wg.Done()
			<-startGate
			req := httptest.NewRequest(http.MethodGet, "/balance?address="+heavyAddr, nil)
			rec := httptest.NewRecorder()
			srv.Router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("/balance status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var bal indexer.Balance
			if err := json.Unmarshal(rec.Body.Bytes(), &bal); err != nil {
				errCh <- fmt.Errorf("/balance decode: %w", err)
				return
			}
			wantSat := uint64((totalItems - spentItems) * 5000)
			if bal.BalanceSatoshi != wantSat {
				errCh <- fmt.Errorf("/balance sat=%d want=%d", bal.BalanceSatoshi, wantSat)
			}
		}()
	}

	lightLatencies := make([]time.Duration, nLight)
	for i := 0; i < nLight; i++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			<-startGate
			t0 := time.Now()
			req := httptest.NewRequest(http.MethodGet, "/balance?address="+lightAddr, nil)
			rec := httptest.NewRecorder()
			srv.Router.ServeHTTP(rec, req)
			lightLatencies[k] = time.Since(t0)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("light /balance status=%d", rec.Code)
			}
		}(i)
	}

	close(startGate)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	stats := idx.AddressQueryStats()
	// 50 /utxos + 50 /balance on heavyAddr -> at most 2 heavy acquisitions (1 for /utxos + 1 for /balance)!
	if stats.HeavyAcquiredTotal > 2 {
		t.Fatalf("expected <=2 heavy acquisitions for 50+50 concurrent same-address queries, got %+v", stats)
	}
	if stats.CoalescedHitsTotal+stats.CacheHitsTotal < 90 {
		t.Fatalf("expected >=90 coalesced/cached hits across 100 heavy calls, got %+v", stats)
	}
	var maxLight time.Duration
	for _, d := range lightLatencies {
		if d > maxLight {
			maxLight = d
		}
	}
	t.Logf("50+50 heavy + 10 light complete: stats=%+v max_light_latency=%v", stats, maxLight)
}
