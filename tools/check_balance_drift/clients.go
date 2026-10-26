package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// apiClient reads the higun HTTP API.
type apiClient struct {
	base string
	cli  http.Client
}

type balanceResp struct {
	ConfirmedSatoshi int64 `json:"confirmed_balance_satoshi"`
	ConfirmedCount   int64 `json:"confirmed_utxo_count"`
}

type utxoResp struct {
	TxID      string `json:"tx_id"`
	Index     string `json:"index"`
	Amount    int64  `json:"amount"`
	IsMempool bool   `json:"is_mempool"`
}

func (c *apiClient) get(path string, out interface{}) error {
	client := c.cli
	client.Timeout = 15 * time.Second
	resp, err := client.Get(c.base + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d for %s", resp.StatusCode, path)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *apiClient) balance(addr string) (*balanceResp, error) {
	var out balanceResp
	if err := c.get("/balance?address="+addr, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *apiClient) utxos(addr string) ([]utxoResp, error) {
	var out struct {
		Utxos []utxoResp `json:"utxos"`
	}
	if err := c.get("/utxos?address="+addr, &out); err != nil {
		return nil, err
	}
	return out.Utxos, nil
}

// nodeClient does minimal JSON-RPC against the chain node.
type nodeClient struct {
	url  string
	user string
	pass string
	cli  http.Client
}

func (n *nodeClient) call(method string, params []interface{}, out interface{}) error {
	client := n.cli
	client.Timeout = 60 * time.Second
	body, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "1.0", "id": "drift", "method": method, "params": params,
	})
	req, err := http.NewRequest("POST", n.url, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(n.user+":"+n.pass)))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decode rpc response: %w", err)
	}
	if envelope.Error != nil {
		return fmt.Errorf("rpc error: %s", envelope.Error.Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(envelope.Result, out)
}

func (n *nodeClient) blockCount() (int64, error) {
	var tip int64
	if err := n.call("getblockcount", nil, &tip); err != nil {
		return 0, err
	}
	return tip, nil
}

// blockOutputAddresses returns the distinct output addresses of a block.
func (n *nodeClient) blockOutputAddresses(height int64) ([]string, error) {
	var block struct {
		Tx []struct {
			Vout []struct {
				ScriptPubKey struct {
					Address   string   `json:"address"`
					Addresses []string `json:"addresses"`
				} `json:"scriptPubKey"`
			} `json:"vout"`
		} `json:"tx"`
	}
	if err := n.call("getblockbyheight", []interface{}{height, 2}, &block); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, tx := range block.Tx {
		for _, vout := range tx.Vout {
			addr := vout.ScriptPubKey.Address
			if addr == "" && len(vout.ScriptPubKey.Addresses) > 0 {
				addr = vout.ScriptPubKey.Addresses[0]
			}
			if addr == "" || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out, nil
}
