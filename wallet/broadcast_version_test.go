package wallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/gin-gonic/gin"
	appconfig "github.com/metaid/utxo_indexer/config"
)

func buildWalletTestTxHex(t *testing.T, version int32, p2pkhOnly bool) (string, string) {
	t.Helper()
	tx := wire.NewMsgTx(version)
	prevHash, err := chainhash.NewHashFromStr(strings.Repeat("3", 64))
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
		tx.AddTxOut(wire.NewTxOut(0, []byte{0x6a, 0x04, 'd', 'a', 't', 'a'}))
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	return hex.EncodeToString(buf.Bytes()), tx.TxHash().String()
}

func captureWalletLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	fn()
	return buf.String()
}

func newBroadcastGuardRouter(t *testing.T, coreURL string, guard appconfig.MVCBroadcastVersionGuardConfig) *gin.Engine {
	t.Helper()
	service, err := NewGatewayService(Config{
		Enabled:                  true,
		Timeout:                  2 * time.Second,
		MVCBroadcastVersionGuard: guard,
		Chains: map[Chain]ChainConfig{
			ChainBTC:  {Enabled: true, CoreURL: coreURL, BroadcastPath: "/btc/broadcast"},
			ChainMVC:  {Enabled: true, CoreURL: coreURL, BroadcastPath: "/btc/broadcast"},
			ChainDOGE: {Enabled: true, CoreURL: coreURL, BroadcastPath: "/btc/broadcast"},
		},
	})
	if err != nil {
		t.Fatalf("NewGatewayService: %v", err)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterRoutes(router, NewGateway(service))
	return router
}

func TestFromAppConfigMapsMVCBroadcastVersionGuard(t *testing.T) {
	got := FromAppConfig(appconfig.WalletGatewayConfig{
		Enabled:        true,
		TimeoutSeconds: 5,
		MVCBroadcastVersionGuard: appconfig.MVCBroadcastVersionGuardConfig{
			Mode:       "warn",
			MinVersion: 10,
		},
	})
	if got.MVCBroadcastVersionGuard.Mode != "warn" || got.MVCBroadcastVersionGuard.MinVersion != 10 {
		t.Fatalf("MVCBroadcastVersionGuard = %+v, want {Mode:warn MinVersion:10}", got.MVCBroadcastVersionGuard)
	}
}

func TestWalletBroadcastMVCVersionGuard(t *testing.T) {
	txV1Hex, _ := buildWalletTestTxHex(t, 1, true)
	txV2Hex, txV2ID := buildWalletTestTxHex(t, 2, true)
	txV2MixedHex, txV2MixedID := buildWalletTestTxHex(t, 2, false)
	txV10Hex, _ := buildWalletTestTxHex(t, 10, true)
	wantTxID := strings.Repeat("d", 64)

	t.Run("mvc warn logs metadata without rawTx and forwards upstream", func(t *testing.T) {
		upstreamCalls := 0
		core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 2000, "msg": wantTxID})
		}))
		defer core.Close()

		router := newBroadcastGuardRouter(t, core.URL, appconfig.MVCBroadcastVersionGuardConfig{
			Mode:       "warn",
			MinVersion: 10,
		})

		logs := captureWalletLogs(t, func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/wallet/v1/mvc/tx/broadcast", strings.NewReader(`{"rawTx":"`+txV2MixedHex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"txid":"`+wantTxID+`"`) {
				t.Fatalf("unexpected body: %s", w.Body.String())
			}
		})
		if upstreamCalls != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
		}
		for _, want := range []string{
			"[MVC-VERSION-GUARD]",
			"endpoint=/wallet/v1/mvc/tx/broadcast",
			"mode=warn",
			"version=2",
			"txid=" + txV2MixedID,
			"vin=1",
			"vout=2",
			"all_p2pkh=false",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs missing %q: %s", want, logs)
			}
		}
		if strings.Contains(logs, txV2MixedHex) {
			t.Fatalf("logs leaked rawTx: %s", logs)
		}
	})

	t.Run("mvc enforce rejects v1 and v2 without forwarding and allows v10", func(t *testing.T) {
		upstreamCalls := 0
		core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 2000, "msg": wantTxID})
		}))
		defer core.Close()

		router := newBroadcastGuardRouter(t, core.URL, appconfig.MVCBroadcastVersionGuardConfig{
			Mode:       "enforce",
			MinVersion: 10,
		})

		for _, tc := range []struct {
			name     string
			rawHex   string
			wantVer  string
			wantTxID string
		}{
			{name: "v1", rawHex: txV1Hex, wantVer: "version=1"},
			{name: "v2", rawHex: txV2Hex, wantVer: "version=2", wantTxID: txV2ID},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logs := captureWalletLogs(t, func() {
					w := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/wallet/v1/mvc/tx/broadcast", strings.NewReader(`{"rawTx":"`+tc.rawHex+`"}`))
					req.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(w, req)

					if w.Code != http.StatusBadRequest {
						t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
					}
					var env Envelope
					if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
						t.Fatalf("Unmarshal response: %v", err)
					}
					if env.Code != CodeBroadcastRejected {
						t.Fatalf("code = %d, want %d", env.Code, CodeBroadcastRejected)
					}
					if !strings.Contains(env.Message, "unsupported MVC transaction version") {
						t.Fatalf("message = %q, want unsupported MVC transaction version", env.Message)
					}
				})
				if !strings.Contains(logs, "[MVC-VERSION-GUARD]") || !strings.Contains(logs, tc.wantVer) {
					t.Fatalf("logs missing guard details: %s", logs)
				}
				if tc.wantTxID != "" && !strings.Contains(logs, "txid="+tc.wantTxID) {
					t.Fatalf("logs missing txid %s: %s", tc.wantTxID, logs)
				}
				if strings.Contains(logs, tc.rawHex) {
					t.Fatalf("logs leaked rawTx: %s", logs)
				}
			})
		}
		if upstreamCalls != 0 {
			t.Fatalf("upstreamCalls = %d after rejected txs, want 0", upstreamCalls)
		}

		logs := captureWalletLogs(t, func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/wallet/v1/mvc/tx/broadcast", strings.NewReader(`{"rawTx":"`+txV10Hex+`"}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("v10 status = %d, want 200; body = %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"txid":"`+wantTxID+`"`) {
				t.Fatalf("unexpected v10 body: %s", w.Body.String())
			}
		})
		if upstreamCalls != 1 {
			t.Fatalf("upstreamCalls = %d after v10, want 1", upstreamCalls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log for v10: %s", logs)
		}
	})

	t.Run("mvc warn and enforce pass through non-deserializable test payload", func(t *testing.T) {
		for _, mode := range []string{"warn", "enforce"} {
			t.Run(mode, func(t *testing.T) {
				upstreamCalls := 0
				core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamCalls++
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 2000, "msg": wantTxID})
				}))
				defer core.Close()

				router := newBroadcastGuardRouter(t, core.URL, appconfig.MVCBroadcastVersionGuardConfig{
					Mode:       mode,
					MinVersion: 10,
				})

				logs := captureWalletLogs(t, func() {
					w := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/wallet/v1/mvc/tx/broadcast", strings.NewReader(`{"rawTx":"deadbeef"}`))
					req.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(w, req)

					if w.Code != http.StatusOK {
						t.Fatalf("status = %d, want 200; body = %s", w.Code, w.Body.String())
					}
				})
				if upstreamCalls != 1 {
					t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
				}
				if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
					t.Fatalf("unexpected guard log for non-deserializable payload: %s", logs)
				}
			})
		}
	})

	t.Run("btc and doge broadcasts are unaffected even when guard is enforce", func(t *testing.T) {
		for _, chain := range []string{"btc", "doge"} {
			t.Run(chain, func(t *testing.T) {
				upstreamCalls := 0
				core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamCalls++
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 2000, "msg": wantTxID})
				}))
				defer core.Close()

				router := newBroadcastGuardRouter(t, core.URL, appconfig.MVCBroadcastVersionGuardConfig{
					Mode:       "enforce",
					MinVersion: 10,
				})

				for _, rawHex := range []string{txV1Hex, txV2Hex} {
					logs := captureWalletLogs(t, func() {
						w := httptest.NewRecorder()
						req := httptest.NewRequest(http.MethodPost, "/wallet/v1/"+chain+"/tx/broadcast", strings.NewReader(`{"rawTx":"`+rawHex+`"}`))
						req.Header.Set("Content-Type", "application/json")
						router.ServeHTTP(w, req)

						if w.Code != http.StatusOK {
							t.Fatalf("%s status = %d, want 200; body = %s", chain, w.Code, w.Body.String())
						}
					})
					if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
						t.Fatalf("%s unexpectedly logged MVC version guard: %s", chain, logs)
					}
				}
				if upstreamCalls != 2 {
					t.Fatalf("%s upstreamCalls = %d, want 2", chain, upstreamCalls)
				}
			})
		}
	})
}
