package blockchain

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
)

type stubAliasResolver struct {
	aliases map[string]string
}

func (s *stubAliasResolver) ResolveTxIDAlias(txid string) (string, bool, error) {
	node, ok := s.aliases[txid]
	return node, ok, nil
}

// /utxos node-validation must query the node txid for MVC aliased parents:
// the public form returns null (indistinguishable from spent), which made the
// validator drop live aliased-parent UTXOs and undercount balances.
func TestGetTxOutResolvesMVCAliasBeforeQuery(t *testing.T) {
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
		if txid == "nodetx" {
			result = `{"value":1.5,"scriptPubKey":{"address":"1Addr","addresses":["1Addr"]}}`
		}
		_ = json.NewEncoder(w).Encode(map[string]json.RawMessage{
			"result": json.RawMessage(result),
			"error":  json.RawMessage("null"),
		})
	}))
	defer srv.Close()

	hostPort := strings.TrimPrefix(srv.URL, "http://")
	host, port := hostPort, ""
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		host, port = hostPort[:i], hostPort[i+1:]
	}

	cfg := &config.Config{Chain: config.ChainMVC}
	cfg.RPC.Host = host
	cfg.RPC.Port = port
	c := &Client{cfg: cfg}
	c.SetTxIDAliasResolver(&stubAliasResolver{aliases: map[string]string{
		"publictx": "nodetx",
	}})

	out, err := c.getTxOut("publictx", 0)
	if err != nil {
		t.Fatalf("getTxOut: %v", err)
	}
	if out == nil {
		t.Fatalf("expected utxo for aliased parent, got nil")
	}
	if len(queried) != 1 || queried[0] != "nodetx" {
		t.Fatalf("expected node to be queried with resolved txid 'nodetx', got %v", queried)
	}

	// non-aliased txids pass through unchanged
	if _, err := c.getTxOut("plaintx", 0); err != nil {
		t.Fatalf("getTxOut plain: %v", err)
	}
	if len(queried) != 2 || queried[1] != "plaintx" {
		t.Fatalf("expected plain txid passthrough, got %v", queried)
	}
}
