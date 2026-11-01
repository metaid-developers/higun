package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
	"github.com/metaid/utxo_indexer/storage"
)

func newCarrierBackfillTestServer(t *testing.T) (*Server, *indexer.UTXOIndexer, *storage.MetaStore) {
	t.Helper()
	// The pause between blocks is bypassed by seeding lastIndexed below the
	// requested start, so the walk exits before processing any block.

	oldGlobalConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		MemUTXOMaxCount: 1,
		RPC:             config.RPCConfig{Chain: "btc"},
	}
	t.Cleanup(func() {
		config.GlobalConfig = oldGlobalConfig
	})

	dataDir := t.TempDir()
	metaStore, err := storage.NewMetaStore(dataDir)
	if err != nil {
		t.Fatalf("NewMetaStore: %v", err)
	}
	t.Cleanup(func() { metaStore.Close() })

	utxoStore, err := storage.NewPebbleStore(config.IndexerParams{}, dataDir, storage.StoreTypeUTXO, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore utxo: %v", err)
	}
	t.Cleanup(func() { utxoStore.Close() })

	idx := indexer.NewUTXOIndexer(config.IndexerParams{}, utxoStore, utxoStore, metaStore, utxoStore)
	carrierStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore carrier: %v", err)
	}
	t.Cleanup(func() { carrierStore.Close() })
	idx.SetCarrierStore(carrierStore)

	server := NewServer(idx, metaStore, make(chan struct{}))
	return server, idx, metaStore
}

func TestCarrierBackfillEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, idx, metaStore := newCarrierBackfillTestServer(t)
	// Seed an indexed height BELOW the requested start (100) so the walk
	// terminates immediately without processing or pausing, and give the
	// indexer a client so the trigger succeeds.
	if err := metaStore.Set([]byte("last_indexed_height"), []byte("99")); err != nil {
		t.Fatalf("seed height: %v", err)
	}
	idx.SetBlockchainClient(&carrierBackfillNoopClient{})

	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/carriers/backfill/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d", rec.Code)
	}
	var status struct {
		Success  bool  `json:"success"`
		Running  bool  `json:"running"`
		Progress int64 `json:"progress"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !status.Success || status.Running {
		t.Fatalf("status = %+v, want success and not running", status)
	}

	// Trigger with reset on a fresh run: started must be true.
	rec = httptest.NewRecorder()
	server.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/carriers/backfill?start=100&reset=true", nil)) // walk exits at once: 100 > 99
	if rec.Code != http.StatusOK {
		t.Fatalf("trigger code = %d body=%s", rec.Code, rec.Body.String())
	}
	var trigger struct {
		Success bool  `json:"success"`
		Started bool  `json:"started"`
		Running bool  `json:"running"`
		Last    int64 `json:"lastIndexed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trigger); err != nil {
		t.Fatalf("decode trigger: %v", err)
	}
	if !trigger.Success || !trigger.Started {
		t.Fatalf("trigger = %+v, want started", trigger)
	}
	// lastIndexed=100 < default start would walk nothing; wait for finish.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if running, _, _ := idx.CarrierBackfillStatus(); !running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if running, _, _ := idx.CarrierBackfillStatus(); running {
		t.Fatal("backfill did not finish")
	}
}

type carrierBackfillNoopClient struct{}

func (c *carrierBackfillNoopClient) GetBlock(height int64) (*indexer.Block, error) {
	return &indexer.Block{Height: int(height)}, nil
}
