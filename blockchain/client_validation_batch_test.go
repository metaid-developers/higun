package blockchain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/indexer"
)

type stubAliasMap map[string]string

func (m stubAliasMap) ResolveTxIDAlias(txID string) (string, bool, error) {
	v, ok := m[strings.ToLower(txID)]
	return v, ok, nil
}

func TestValidateUTXOsBatchPreservesAliasFallbackAndOutOfOrderIDs(t *testing.T) {
	const (
		txLive       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		txSpent      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		txAliasPub   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		txAliasNode  = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
		txBadAmt     = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		addr         = "1BatchTestAddress111111111111111111"
	)

	var httpCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		var reqs []struct {
			ID     int           `json:"id"`
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Return responses in REVERSE order to verify ID matching.
		resps := make([]map[string]interface{}, len(reqs))
		for i, req := range reqs {
			txid, _ := req.Params[0].(string)
			var result interface{}
			switch txid {
			case txLive:
				result = map[string]interface{}{
					"value":        0.0001, // 10000 sats
					"scriptPubKey": map[string]interface{}{"addresses": []string{addr}},
				}
			case txSpent:
				result = nil
			case txAliasPub:
				result = nil // primary form returns null -> triggers degraded alias fallback!
			case txAliasNode:
				result = map[string]interface{}{
					"value":        0.0002, // 20000 sats
					"scriptPubKey": map[string]interface{}{"address": addr},
				}
			case txBadAmt:
				result = map[string]interface{}{
					"value":        0.0009, // mismatch vs 30000 sats
					"scriptPubKey": map[string]interface{}{"address": addr},
				}
			}
			resps[len(reqs)-1-i] = map[string]interface{}{
				"id":     req.ID,
				"result": result,
				"error":  nil,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resps)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	client := &Client{
		cfg: &config.Config{
			Chain: config.ChainMVC,
			RPC: config.RPCConfig{
				Chain: config.ChainMVC,
				Host:  u.Hostname(),
				Port:  u.Port(),
			},
			UTXOValidationRPCTimeoutSeconds: 5,
		},
	}
	client.SetTxIDAliasResolver(stubAliasMap{
		txAliasPub: txAliasNode,
		txLive:     "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", // dead alias; MUST NOT be queried since primary succeeded!
	})

	items := []indexer.UTXOValidationItem{
		{TxID: txLive, Index: 0, Address: addr, Amount: 10000},
		{TxID: txSpent, Index: 1, Address: addr, Amount: 10000},
		{TxID: txAliasPub, Index: 0, Address: addr, Amount: 20000},
		{TxID: txBadAmt, Index: 0, Address: addr, Amount: 30000},
	}
	got, err := client.ValidateUTXOsBatch(context.Background(), items)
	if err != nil {
		t.Fatalf("ValidateUTXOsBatch failed: %v", err)
	}
	want := []bool{true, false, true, false}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("item %d: got %v, want %v (all=%v)", i, got[i], want[i], got)
		}
	}
	// Expect exactly 2 HTTP batch calls: primary (4 items) + degraded alias fallback (1 item).
	if httpCalls.Load() != 2 {
		t.Fatalf("expected 2 batch HTTP calls, got %d", httpCalls.Load())
	}

	// Verify already-canceled context aborts immediately without hitting RPC.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.ValidateUTXOsBatch(canceledCtx, items); err == nil {
		t.Fatalf("expected context canceled error")
	}
	if httpCalls.Load() != 2 {
		t.Fatalf("canceled context should not issue HTTP call, got %d", httpCalls.Load())
	}
}
