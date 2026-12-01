package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
)

func buildAPITestTxHex(t *testing.T, version int32, p2pkhOnly bool) (string, string) {
	t.Helper()
	tx := wire.NewMsgTx(version)
	prevHash, err := chainhash.NewHashFromStr(strings.Repeat("2", 64))
	if err != nil {
		t.Fatalf("NewHashFromStr: %v", err)
	}
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(prevHash, 0), []byte{0x01, 0x02}, nil))

	p2pkhScript := make([]byte, 25)
	p2pkhScript[0] = 0x76
	p2pkhScript[1] = 0xa9
	p2pkhScript[2] = 0x14
	for i := 3; i < 23; i++ {
		p2pkhScript[i] = byte(i)
	}
	p2pkhScript[23] = 0x88
	p2pkhScript[24] = 0xac
	tx.AddTxOut(wire.NewTxOut(1000, p2pkhScript))
	if !p2pkhOnly {
		tx.AddTxOut(wire.NewTxOut(0, []byte{0x6a, 0x03, 'm', 'v', 'c'}))
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	return hex.EncodeToString(buf.Bytes()), tx.TxHash().String()
}

func captureAPILogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	fn()
	return buf.String()
}

func withMVCGuardConfig(t *testing.T, guard config.MVCBroadcastVersionGuardConfig) {
	t.Helper()
	original := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		Chain:                    config.ChainMVC,
		Network:                  "mainnet",
		MVCBroadcastVersionGuard: guard,
	}
	t.Cleanup(func() { config.GlobalConfig = original })
}

func TestBroadcastMvcTxVersionGuard(t *testing.T) {
	txV1Hex, _ := buildAPITestTxHex(t, 1, true)
	txV2Hex, txV2ID := buildAPITestTxHex(t, 2, true)
	txV2NonP2PKHHex, txV2NonP2PKHID := buildAPITestTxHex(t, 2, false)
	txV10Hex, _ := buildAPITestTxHex(t, 10, true)
	wantTxID := strings.Repeat("c", 64)

	t.Run("mode off allows v2 without log", func(t *testing.T) {
		withMVCGuardConfig(t, config.MVCBroadcastVersionGuardConfig{Mode: "off", MinVersion: 10})
		server := NewServer(nil, nil, make(chan struct{}))
		calls := 0
		server.broadcastTxHexFn = func(raw string) (string, error) {
			calls++
			return wantTxID, nil
		}

		logs := captureAPILogs(t, func() {
			req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"`+txV2Hex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"txid":"`+wantTxID+`"`) || !strings.Contains(rec.Body.String(), `"message":""`) {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
		})
		if calls != 1 {
			t.Fatalf("broadcast calls = %d, want 1", calls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log in off mode: %s", logs)
		}
	})

	t.Run("mode warn allows v2 and logs metadata without leaking rawTx", func(t *testing.T) {
		withMVCGuardConfig(t, config.MVCBroadcastVersionGuardConfig{Mode: "warn", MinVersion: 10})
		server := NewServer(nil, nil, make(chan struct{}))
		calls := 0
		server.broadcastTxHexFn = func(raw string) (string, error) {
			calls++
			return wantTxID, nil
		}

		logs := captureAPILogs(t, func() {
			req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"`+txV2NonP2PKHHex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"txid":"`+wantTxID+`"`) {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
		})
		if calls != 1 {
			t.Fatalf("broadcast calls = %d, want 1", calls)
		}
		for _, want := range []string{
			"[MVC-VERSION-GUARD]",
			"endpoint=/mvc/broadcast",
			"mode=warn",
			"version=2",
			"txid=" + txV2NonP2PKHID,
			"vin=1",
			"vout=2",
			"all_p2pkh=false",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs missing %q: %s", want, logs)
			}
		}
		if strings.Contains(logs, txV2NonP2PKHHex) {
			t.Fatalf("logs leaked rawTx: %s", logs)
		}
	})

	t.Run("mode enforce rejects v1 and v2 without calling broadcaster and allows v10", func(t *testing.T) {
		withMVCGuardConfig(t, config.MVCBroadcastVersionGuardConfig{Mode: "enforce", MinVersion: 10})
		server := NewServer(nil, nil, make(chan struct{}))
		calls := 0
		server.broadcastTxHexFn = func(raw string) (string, error) {
			calls++
			return wantTxID, nil
		}

		for _, tc := range []struct {
			name    string
			rawHex  string
			version string
		}{
			{name: "v1", rawHex: txV1Hex, version: "version=1"},
			{name: "v2", rawHex: txV2Hex, version: "version=2"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logs := captureAPILogs(t, func() {
					req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"`+tc.rawHex+`"}`))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					server.Router.ServeHTTP(rec, req)

					if rec.Code != http.StatusOK {
						t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
					}
					body := rec.Body.String()
					if !strings.Contains(body, `"txid":""`) || !strings.Contains(body, "unsupported MVC transaction version") {
						t.Fatalf("unexpected reject body: %s", body)
					}
				})
				if !strings.Contains(logs, "[MVC-VERSION-GUARD]") || !strings.Contains(logs, tc.version) {
					t.Fatalf("missing guard log for %s: %s", tc.name, logs)
				}
				if strings.Contains(logs, tc.rawHex) {
					t.Fatalf("logs leaked rawTx: %s", logs)
				}
			})
		}
		if calls != 0 {
			t.Fatalf("broadcast calls = %d after rejected txs, want 0", calls)
		}

		logs := captureAPILogs(t, func() {
			req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"`+txV10Hex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("v10 status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"txid":"`+wantTxID+`"`) || !strings.Contains(rec.Body.String(), `"message":""`) {
				t.Fatalf("unexpected v10 body: %s", rec.Body.String())
			}
		})
		if calls != 1 {
			t.Fatalf("broadcast calls = %d after v10, want 1", calls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log for v10: %s", logs)
		}
	})

	t.Run("mode warn with real blockchain client logs only once", func(t *testing.T) {
		rpcCalls := 0
		rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode rpc: %v", err)
			}
			var result any
			switch req.Method {
			case "getinfo", "getnetworkinfo":
				result = map[string]any{"version": 240000}
			case "sendrawtransaction":
				rpcCalls++
				result = wantTxID
			default:
				t.Fatalf("unexpected rpc method: %s", req.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
		}))
		defer rpcServer.Close()

		parsed, err := url.Parse(rpcServer.URL)
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		cfg := &config.Config{
			Chain:   config.ChainMVC,
			Network: "mainnet",
			RPC: config.RPCConfig{
				Chain:    config.ChainMVC,
				Host:     parsed.Hostname(),
				Port:     parsed.Port(),
				User:     "user",
				Password: "pass",
			},
			MVCBroadcastVersionGuard: config.MVCBroadcastVersionGuardConfig{
				Mode:       "warn",
				MinVersion: 10,
			},
		}
		original := config.GlobalConfig
		config.GlobalConfig = cfg
		t.Cleanup(func() { config.GlobalConfig = original })

		bcClient, err := blockchain.NewClient(cfg)
		if err != nil {
			t.Fatalf("blockchain.NewClient: %v", err)
		}
		t.Cleanup(bcClient.Shutdown)

		server := NewServer(nil, nil, make(chan struct{}))
		server.bcClient = bcClient

		logs := captureAPILogs(t, func() {
			req := httptest.NewRequest(http.MethodPost, "/mvc/broadcast", strings.NewReader(`{"hex":"`+txV2Hex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"txid":"`+wantTxID+`"`) {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
		})
		if rpcCalls != 1 {
			t.Fatalf("rpcCalls = %d, want 1", rpcCalls)
		}
		if count := strings.Count(logs, "[MVC-VERSION-GUARD]"); count != 1 {
			t.Fatalf("guard log count = %d, want 1; logs:\n%s", count, logs)
		}
		if !strings.Contains(logs, "endpoint=/mvc/broadcast") || !strings.Contains(logs, "txid="+txV2ID) {
			t.Fatalf("unexpected guard log: %s", logs)
		}
		if strings.Contains(logs, txV2Hex) {
			t.Fatalf("logs leaked rawTx: %s", logs)
		}
	})
}

func TestBroadcastTxEndpointGuardsMVCOnly(t *testing.T) {
	txV2Hex, _ := buildAPITestTxHex(t, 2, true)
	txV10Hex, _ := buildAPITestTxHex(t, 10, true)
	wantTxID := strings.Repeat("e", 64)

	newTestServerForChain := func(t *testing.T, chain string, rpcCalls *int) *Server {
		t.Helper()
		rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode rpc: %v", err)
			}
			var result any
			switch req.Method {
			case "getinfo", "getnetworkinfo":
				result = map[string]any{"version": 240000}
			case "sendrawtransaction":
				*rpcCalls++
				result = wantTxID
			default:
				t.Fatalf("unexpected rpc method: %s", req.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
		}))
		t.Cleanup(rpcServer.Close)

		parsed, err := url.Parse(rpcServer.URL)
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		cfg := &config.Config{
			Chain:   chain,
			Network: "mainnet",
			RPC: config.RPCConfig{
				Chain:    chain,
				Host:     parsed.Hostname(),
				Port:     parsed.Port(),
				User:     "user",
				Password: "pass",
			},
			MVCBroadcastVersionGuard: config.MVCBroadcastVersionGuardConfig{
				Mode:       "enforce",
				MinVersion: 10,
			},
		}
		original := config.GlobalConfig
		config.GlobalConfig = cfg
		t.Cleanup(func() { config.GlobalConfig = original })

		bcClient, err := blockchain.NewClient(cfg)
		if err != nil {
			t.Fatalf("blockchain.NewClient: %v", err)
		}
		t.Cleanup(bcClient.Shutdown)

		server := NewServer(nil, nil, make(chan struct{}))
		server.bcClient = bcClient
		return server
	}

	t.Run("mvc chain rejects v2 and allows v10 on /btc/broadcast", func(t *testing.T) {
		rpcCalls := 0
		server := newTestServerForChain(t, config.ChainMVC, &rpcCalls)

		req := httptest.NewRequest(http.MethodPost, "/btc/broadcast", strings.NewReader(`{"rawTx":"`+txV2Hex+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":-2003`) || !strings.Contains(rec.Body.String(), "unsupported MVC transaction version") {
			t.Fatalf("unexpected v2 response: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rpcCalls != 0 {
			t.Fatalf("rpcCalls = %d after v2 reject, want 0", rpcCalls)
		}

		req = httptest.NewRequest(http.MethodPost, "/btc/broadcast", strings.NewReader(`{"rawTx":"`+txV10Hex+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		server.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":2000`) || !strings.Contains(rec.Body.String(), wantTxID) {
			t.Fatalf("unexpected v10 response: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rpcCalls != 1 {
			t.Fatalf("rpcCalls = %d after v10, want 1", rpcCalls)
		}
	})

	t.Run("btc chain allows v2 on /btc/broadcast", func(t *testing.T) {
		rpcCalls := 0
		server := newTestServerForChain(t, config.ChainBTC, &rpcCalls)

		logs := captureAPILogs(t, func() {
			req := httptest.NewRequest(http.MethodPost, "/btc/broadcast", strings.NewReader(`{"rawTx":"`+txV2Hex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":2000`) || !strings.Contains(rec.Body.String(), wantTxID) {
				t.Fatalf("unexpected btc v2 response: status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
		if rpcCalls != 1 {
			t.Fatalf("rpcCalls = %d, want 1", rpcCalls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log for btc: %s", logs)
		}
	})
}
