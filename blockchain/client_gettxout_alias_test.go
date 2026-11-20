package blockchain

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
)

// 64-hex-char fake txids (chainhash rejects longer strings).
var (
	publicTxID = strings.Repeat("a", 56) + "11111111"
	nodeTxID   = strings.Repeat("b", 56) + "22222222"
	plainTxID  = strings.Repeat("c", 56) + "33333333"
)

type stubAliasResolver struct {
	aliases map[string]string
}

func (s *stubAliasResolver) ResolveTxIDAlias(txid string) (string, bool, error) {
	node, ok := s.aliases[txid]
	return node, ok, nil
}

func newGetTxOutTestClient(t *testing.T, srvURL string, aliases map[string]string) *Client {
	hostPort := strings.TrimPrefix(srvURL, "http://")
	host, port := hostPort, ""
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		host, port = hostPort[:i], hostPort[i+1:]
	}
	cfg := &config.Config{Chain: config.ChainMVC}
	cfg.RPC.Host = host
	cfg.RPC.Port = port
	c := &Client{cfg: cfg}
	c.SetTxIDAliasResolver(&stubAliasResolver{aliases: aliases})
	return c
}

// MVC aliased parents: the income row's public txid form returns null from
// the node, so getTxOut falls back to the alias form — a degraded SECOND
// query, never a redirect. (A redirect once cleared /utxos for entire
// wallets: the alias map pointed at a txid the node does not know, and live
// queries died with it.)
func TestGetTxOutFallsBackToAliasFormOnNull(t *testing.T) {
	queried := make([]string, 0, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		txid := ""
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &txid)
		}
		queried = append(queried, txid)

		result := "null"
		if txid == nodeTxID {
			result = `{"value":1.5,"scriptPubKey":{"address":"1Addr","addresses":["1Addr"]}}`
		}
		_ = json.NewEncoder(w).Encode(map[string]json.RawMessage{
			"result": json.RawMessage(result),
			"error":  json.RawMessage("null"),
		})
	}))
	defer srv.Close()

	c := newGetTxOutTestClient(t, srv.URL, map[string]string{publicTxID: nodeTxID})

	out, err := c.getTxOut(publicTxID, 0)
	if err != nil {
		t.Fatalf("getTxOut: %v", err)
	}
	if out == nil {
		t.Fatalf("expected utxo for aliased parent, got nil")
	}
	if len(queried) != 2 || queried[0] != publicTxID || queried[1] != nodeTxID {
		t.Fatalf("expected original form first, then alias fallback, got %v", queried)
	}

	// non-aliased txids pass through unchanged
	if _, err := c.getTxOut(plainTxID, 0); err != nil {
		t.Fatalf("getTxOut plain: %v", err)
	}
	if len(queried) != 3 || queried[2] != plainTxID {
		t.Fatalf("expected plain txid passthrough, got %v", queried)
	}
}

// REGRESSION (prod 2026-11-21): the alias map can point at a txid the node
// does not know (bsvwire computes a different TxHash for version-10 txs than
// the node). When the original form is LIVE, the validator must keep the
// utxo instead of redirecting the query to the dead alias form — a redirect
// cleared /utxos for entire wallets.
func TestGetTxOutDoesNotRedirectLiveOriginalForm(t *testing.T) {
	liveTx := strings.Repeat("d", 60) + "9999" // 64 hex chars
	deadTx := strings.Repeat("e", 60) + "8888" // 64 hex chars
	queried := make([]string, 0, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		txid := ""
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &txid)
		}
		queried = append(queried, txid)

		result := "null"
		if txid == liveTx {
			result = `{"value":95.18086912,"scriptPubKey":{"addresses":["12ghVWG1yAgNjzXj4mr3qK9DgyornMUikZ"]}}`
		}
		_ = json.NewEncoder(w).Encode(map[string]json.RawMessage{
			"result": json.RawMessage(result),
			"error":  json.RawMessage("null"),
		})
	}))
	defer srv.Close()

	c := newGetTxOutTestClient(t, srv.URL, map[string]string{
		liveTx: deadTx,
	})

	out, err := c.getTxOut(liveTx, 1)
	if err != nil {
		t.Fatalf("getTxOut: %v", err)
	}
	if out == nil {
		t.Fatalf("live original form must be kept, got nil (redirected to dead alias)")
	}
	if len(queried) != 1 || queried[0] != liveTx {
		t.Fatalf("live original form must not trigger the alias fallback, got %v", queried)
	}
}
