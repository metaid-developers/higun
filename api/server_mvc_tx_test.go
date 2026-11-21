package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
)

func withMVCConfig(t *testing.T) {
	t.Helper()
	original := config.GlobalConfig
	config.GlobalConfig = &config.Config{Chain: config.ChainMVC}
	t.Cleanup(func() { config.GlobalConfig = original })
}

func withBTCConfig(t *testing.T) {
	t.Helper()
	original := config.GlobalConfig
	config.GlobalConfig = &config.Config{Chain: config.ChainBTC}
	t.Cleanup(func() { config.GlobalConfig = original })
}

func TestGetMvcRawTxReturnsCanonicalAndLegacyTxids(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	// version-10 style response: node txid differs from the legacy form.
	server.getRawTxHexFn = func(txid string) (string, string, error) {
		if txid != strings.Repeat("a", 64) {
			t.Fatalf("requested txid = %s", txid)
		}
		return "01000000010000000000", strings.Repeat("b", 64), nil
	}

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("A", 64)+"/raw", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"txid":"`+strings.Repeat("b", 64)+`"`) {
		t.Fatalf("body missing canonical txid: %s", body)
	}
	if !strings.Contains(body, `"txHex":"01000000010000000000"`) {
		t.Fatalf("body missing txHex: %s", body)
	}
	if !strings.Contains(body, `"legacyTxid"`) {
		t.Fatalf("body missing legacyTxid for version-10 tx: %s", body)
	}
}

func TestGetMvcRawTxOmitsLegacyTxidWhenEqual(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	// version-1 style: legacy form equals the node form.
	txHex := "01000000010000000000"
	legacy := blockchain.LegacyTxIDFromHex(txHex)
	server.getRawTxHexFn = func(txid string) (string, string, error) {
		return txHex, legacy, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("a", 64)+"/raw", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "legacyTxid") {
		t.Fatalf("legacyTxid must be omitted when it equals the canonical txid: %s", rec.Body.String())
	}
}

func TestGetMvcRawTxNotFound(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getRawTxHexFn = func(txid string) (string, string, error) {
		return "", "", blockchain.ErrTransactionNotFound
	}

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("a", 64)+"/raw", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body = %s", rec.Code, rec.Body.String())
	}
}

func TestGetMvcRawTxRejectsInvalidTxid(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/notahex/raw", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestMvcEndpointsRequireMVCChain(t *testing.T) {
	withBTCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("a", 64)+"/raw", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw tx status = %d, want 400 on btc chain", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"0100"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("broadcast status = %d, want 400 on btc chain", rec.Code)
	}
}

func TestBroadcastMvcTxReturnsNodeTxid(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.broadcastTxHexFn = func(hex string) (string, error) {
		if hex != "01000000010000000000" {
			t.Fatalf("broadcast hex = %s", hex)
		}
		return strings.Repeat("c", 64), nil
	}

	req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"01000000010000000000"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"txid":"`+strings.Repeat("c", 64)+`"`) || !strings.Contains(body, `"message":""`) {
		t.Fatalf("unexpected broadcast body: %s", body)
	}
}

func TestBroadcastMvcTxReturnsNodeError(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.broadcastTxHexFn = func(hex string) (string, error) {
		return "", &mockBroadcastError{msg: "txn-mempool-conflict"}
	}

	req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"0100"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with node error message", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "txn-mempool-conflict") {
		t.Fatalf("body missing node error: %s", rec.Body.String())
	}
}

func TestBroadcastMvcTxRejectsMissingHex(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))

	req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

type mockBroadcastError struct{ msg string }

func (e *mockBroadcastError) Error() string { return e.msg }

func TestGetMvcTxProofReturnsProof(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getTxProofFn = func(txid string) (*blockchain.TxMerkleProof, error) {
		if txid != strings.Repeat("a", 64) {
			t.Fatalf("requested txid = %s", txid)
		}
		return &blockchain.TxMerkleProof{
			TxID:         strings.Repeat("b", 64),
			LegacyTxID:   strings.Repeat("a", 64),
			Height:       800000,
			BlockHash:    strings.Repeat("c", 64),
			BlockHeader:  strings.Repeat("00", 80),
			MerkleBranch: []string{strings.Repeat("dd", 32), strings.Repeat("ee", 32)},
			TxIndex:      3,
			TxHex:        "01000000010000000000",
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("a", 64)+"/proof", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"height":800000`, `"txIndex":3`, `"blockHeader"`, `"merkleBranch"`, `"txHex"`, `"legacyTxid"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestGetMvcTxProofUnconfirmedIs404(t *testing.T) {
	withMVCConfig(t)
	server := NewServer(nil, nil, make(chan struct{}))
	server.getTxProofFn = func(txid string) (*blockchain.TxMerkleProof, error) {
		return nil, blockchain.ErrTxUnconfirmed
	}

	req := httptest.NewRequest(http.MethodGet, "/mvc/tx/"+strings.Repeat("a", 64)+"/proof", nil)
	rec := httptest.NewRecorder()
	server.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for unconfirmed tx", rec.Code)
	}
}
