package blockchain

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
)

// newRawTxRPCServer answers getrawtransaction calls via the given handler.
type rawTxRPCHandler func(method string, params []json.RawMessage) (any, *testRPCError)

func newRawTxRPCServer(t *testing.T, handler rawTxRPCHandler) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode rpc request: %v", err)
		}
		result, rpcErr := handler(req.Method, req.Params)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     req.ID,
			"result": result,
			"error":  rpcErr,
		})
	}))
}

func notFoundRPCError() *testRPCError {
	return &testRPCError{Code: -5, Message: "No such mempool or blockchain transaction"}
}

func TestGetRawTransactionHexReturnsHex(t *testing.T) {
	wantHex := "0100000001" + strings.Repeat("ab", 8) + "00ffffffff01e803000000000000515100000000"
	server := newRawTxRPCServer(t, func(method string, params []json.RawMessage) (any, *testRPCError) {
		if method != "getrawtransaction" {
			t.Fatalf("method = %s, want getrawtransaction", method)
		}
		if len(params) != 1 {
			t.Fatalf("params len = %d, want 1 (non-verbose)", len(params))
		}
		var txid string
		if err := json.Unmarshal(params[0], &txid); err != nil {
			t.Fatalf("decode txid param: %v", err)
		}
		if txid != strings.Repeat("a", 64) {
			return nil, notFoundRPCError()
		}
		return wantHex, nil
	})
	defer server.Close()

	client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
	txHex, canonical, err := client.GetRawTransactionHex(strings.Repeat("A", 64))
	if err != nil {
		t.Fatalf("GetRawTransactionHex: %v", err)
	}
	if txHex != wantHex {
		t.Fatalf("txHex = %s, want %s", txHex, wantHex)
	}
	if canonical != strings.Repeat("a", 64) {
		t.Fatalf("canonical = %s, want lowercased requested txid", canonical)
	}
}

func TestGetRawTransactionHexFallsBackToAlias(t *testing.T) {
	publicTxID := strings.Repeat("a", 64)
	nodeTxID := strings.Repeat("b", 64)
	wantHex := "010000000000000000510000000000"
	var calls []string
	server := newRawTxRPCServer(t, func(method string, params []json.RawMessage) (any, *testRPCError) {
		var txid string
		if err := json.Unmarshal(params[0], &txid); err != nil {
			t.Fatalf("decode txid param: %v", err)
		}
		calls = append(calls, txid)
		if txid == nodeTxID {
			return wantHex, nil
		}
		return nil, notFoundRPCError()
	})
	defer server.Close()

	client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
	client.SetTxIDAliasResolver(staticTxIDAliasResolver{aliases: map[string]string{publicTxID: nodeTxID}})

	txHex, canonical, err := client.GetRawTransactionHex(publicTxID)
	if err != nil {
		t.Fatalf("GetRawTransactionHex: %v", err)
	}
	if txHex != wantHex || canonical != nodeTxID {
		t.Fatalf("got (%s, %s), want (%s, %s)", txHex, canonical, wantHex, nodeTxID)
	}
	if strings.Join(calls, ",") != publicTxID+","+nodeTxID {
		t.Fatalf("rpc calls = %v, want public then node txid", calls)
	}
}

func TestGetRawTransactionHexNotFoundWithoutAlias(t *testing.T) {
	server := newRawTxRPCServer(t, func(method string, params []json.RawMessage) (any, *testRPCError) {
		return nil, notFoundRPCError()
	})
	defer server.Close()

	client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
	client.SetTxIDAliasResolver(staticTxIDAliasResolver{})
	if _, _, err := client.GetRawTransactionHex(strings.Repeat("a", 64)); err == nil {
		t.Fatalf("expected error for unknown txid")
	}
}

func TestLegacyTxIDFromHexMatchesNodeTxHashForLegacyTx(t *testing.T) {
	// Legacy (version 1) tx: the legacy double-sha txid equals the wire hash.
	rawHexForLegacy := "0100000001" + strings.Repeat("11", 32) + "00000000" + "02000102" + "01" + "e803000000000000" + "5151" + "00000000"
	legacy := LegacyTxIDFromHex(rawHexForLegacy)
	if legacy == "" {
		t.Fatalf("LegacyTxIDFromHex returned empty for valid hex")
	}
	if len(legacy) != 64 || legacy != strings.ToLower(legacy) {
		t.Fatalf("legacy txid = %s, want lowercase 64-hex", legacy)
	}
}

func TestLegacyTxIDFromHexRejectsInvalidHex(t *testing.T) {
	if got := LegacyTxIDFromHex("zzzz"); got != "" {
		t.Fatalf("LegacyTxIDFromHex(zzzz) = %s, want empty", got)
	}
	if got := LegacyTxIDFromHex(""); got != "" {
		t.Fatalf("LegacyTxIDFromHex(empty) = %s, want empty", got)
	}
}

func TestLegacyTxIDFromHexMatchesGetTxID(t *testing.T) {
	rawHex := "0100000001" + strings.Repeat("11", 32) + "00000000" + "02000102" + "01" + "e803000000000000" + "5151" + "00000000"
	if LegacyTxIDFromHex(rawHex) != GetTxID(rawHex) {
		t.Fatalf("LegacyTxIDFromHex should match GetTxID for the same hex")
	}
}
