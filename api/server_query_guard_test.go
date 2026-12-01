package api

import (
	"context"
	"encoding/json"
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
