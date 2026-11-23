package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/indexer"
)

func TestGetSwapUTXOsReturnsBareArray(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getSwapUTXOsFn = func(scripthash, txid string, includeSpent, includeMempool bool) ([]indexer.SwapUTXO, error) {
		if scripthash != strings.Repeat("a", 64) {
			t.Fatalf("scripthash = %s", scripthash)
		}
		if !includeSpent || !includeMempool {
			t.Fatalf("spent=%v includeMempool=%v", includeSpent, includeMempool)
		}
		spender := strings.Repeat("c", 64)
		return []indexer.SwapUTXO{
			{
				TxID:      strings.Repeat("b", 64),
				Vout:      1,
				Satoshis:  6666666,
				ScriptHex: "515151",
				Height:    880001,
				SpentBy:   &spender,
			},
			{
				TxID:      strings.Repeat("d", 64),
				Vout:      0,
				Satoshis:  7777777,
				ScriptHex: "525252",
				Mempool:   true,
			},
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/swap/utxos?scripthash="+strings.Repeat("A", 64)+"&spent=true&includeMempool=1", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "[") {
		t.Fatalf("response should be a bare array: %s", body)
	}
	for _, want := range []string{`"txid":"`, `"vout":1`, `"satoshis":6666666`, `"scriptHex":"515151"`, `"height":880001`, `"spentBy":"`, `"mempool":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestGetSwapUTXOsEmptyIsArray(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getSwapUTXOsFn = func(scripthash, txid string, includeSpent, includeMempool bool) ([]indexer.SwapUTXO, error) {
		return nil, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/swap/utxos?txid="+strings.Repeat("a", 64), nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty result should serialize as [], got %d %s", rec.Code, rec.Body.String())
	}
}

func TestGetSwapUTXOsRejectsMissingParams(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	req := httptest.NewRequest(http.MethodGet, "/swap/utxos", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/swap/utxos?txid=badtxid", nil)
	rec = httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid txid status = %d, want 400", rec.Code)
	}
}

func TestGetSwapUTXOsReportsDisabledIndex(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getSwapUTXOsFn = func(scripthash, txid string, includeSpent, includeMempool bool) ([]indexer.SwapUTXO, error) {
		return nil, indexer.ErrSwapIndexDisabled
	}

	req := httptest.NewRequest(http.MethodGet, "/swap/utxos?scripthash="+strings.Repeat("a", 64), nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 with disabled-index message", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "swap index disabled") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}
