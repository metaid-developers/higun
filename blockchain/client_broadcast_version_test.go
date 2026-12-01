package blockchain

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
)

func buildBroadcastTestTxHex(t *testing.T, version int32, p2pkhOnly bool) (string, string) {
	t.Helper()
	tx := wire.NewMsgTx(version)
	prevHash, err := chainhash.NewHashFromStr(strings.Repeat("1", 64))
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
		tx.AddTxOut(wire.NewTxOut(0, []byte{0x6a, 0x04, 't', 'e', 's', 't'}))
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	return hex.EncodeToString(buf.Bytes()), tx.TxHash().String()
}

func newSendRawTxRPCServer(t *testing.T, wantTxID string, sendCalls *int) *httptest.Server {
	t.Helper()
	return newRawTxRPCServer(t, func(method string, params []json.RawMessage) (any, *testRPCError) {
		switch method {
		case "getinfo", "getnetworkinfo":
			return map[string]any{"version": 240000}, nil
		case "sendrawtransaction":
			*sendCalls++
			return wantTxID, nil
		default:
			t.Fatalf("unexpected rpc method: %s", method)
			return nil, nil
		}
	})
}

func captureLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	fn()
	return buf.String()
}

func TestSendRawTransactionMVCVersionGuard(t *testing.T) {
	txV1Hex, _ := buildBroadcastTestTxHex(t, 1, true)
	txV2P2PKHHex, txV2P2PKHTxID := buildBroadcastTestTxHex(t, 2, true)
	txV2MixedHex, txV2MixedTxID := buildBroadcastTestTxHex(t, 2, false)
	txV10Hex, _ := buildBroadcastTestTxHex(t, 10, true)

	wantRPCResult := strings.Repeat("a", 64)

	t.Run("mvc mode off allows v2 without log", func(t *testing.T) {
		rpcCalls := 0
		server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
		defer server.Close()

		client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
		client.cfg.MVCBroadcastVersionGuard = config.MVCBroadcastVersionGuardConfig{Mode: "off", MinVersion: 10}

		logs := captureLogs(t, func() {
			txid, err := client.SendRawTransaction(txV2P2PKHHex)
			if err != nil {
				t.Fatalf("SendRawTransaction: %v", err)
			}
			if txid != wantRPCResult {
				t.Fatalf("txid = %s, want %s", txid, wantRPCResult)
			}
		})
		if rpcCalls != 1 {
			t.Fatalf("rpcCalls = %d, want 1", rpcCalls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log in off mode: %s", logs)
		}
	})

	t.Run("mvc mode warn logs metadata without rawTx and forwards", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			rawHex      string
			wantTxID    string
			wantVout    string
			wantAllP2PK string
		}{
			{name: "all p2pkh", rawHex: txV2P2PKHHex, wantTxID: txV2P2PKHTxID, wantVout: "vout=1", wantAllP2PK: "all_p2pkh=true"},
			{name: "non-p2pkh output", rawHex: txV2MixedHex, wantTxID: txV2MixedTxID, wantVout: "vout=2", wantAllP2PK: "all_p2pkh=false"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rpcCalls := 0
				server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
				defer server.Close()

				client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
				client.cfg.MVCBroadcastVersionGuard = config.MVCBroadcastVersionGuardConfig{Mode: "warn"}

				logs := captureLogs(t, func() {
					txid, err := client.SendRawTransaction(tc.rawHex)
					if err != nil {
						t.Fatalf("SendRawTransaction: %v", err)
					}
					if txid != wantRPCResult {
						t.Fatalf("txid = %s, want %s", txid, wantRPCResult)
					}
				})
				if rpcCalls != 1 {
					t.Fatalf("rpcCalls = %d, want 1", rpcCalls)
				}
				for _, want := range []string{
					"[MVC-VERSION-GUARD]",
					"endpoint=SendRawTransaction",
					"mode=warn",
					"version=2",
					"txid=" + tc.wantTxID,
					"vin=1",
					tc.wantVout,
					tc.wantAllP2PK,
				} {
					if !strings.Contains(logs, want) {
						t.Fatalf("logs missing %q: %s", want, logs)
					}
				}
				if strings.Contains(logs, tc.rawHex) {
					t.Fatalf("logs leaked rawTx: %s", logs)
				}
			})
		}
	})

	t.Run("mvc mode enforce rejects v1 and v2 before rpc and allows v10", func(t *testing.T) {
		rpcCalls := 0
		server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
		defer server.Close()

		client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
		client.cfg.MVCBroadcastVersionGuard = config.MVCBroadcastVersionGuardConfig{Mode: "enforce", MinVersion: 10}

		for _, rawHex := range []string{txV1Hex, txV2P2PKHHex} {
			logs := captureLogs(t, func() {
				_, err := client.SendRawTransaction(rawHex)
				if err == nil {
					t.Fatalf("expected version guard error for %s", rawHex[:8])
				}
				var versionErr *MVCBroadcastVersionError
				if !errors.As(err, &versionErr) {
					t.Fatalf("err = %T (%v), want *MVCBroadcastVersionError", err, err)
				}
				if !strings.Contains(err.Error(), "unsupported MVC transaction version") {
					t.Fatalf("err = %q, want unsupported MVC transaction version", err.Error())
				}
			})
			if strings.Contains(logs, rawHex) {
				t.Fatalf("logs leaked rawTx: %s", logs)
			}
			if !strings.Contains(logs, "[MVC-VERSION-GUARD]") {
				t.Fatalf("expected guard log on reject, got: %s", logs)
			}
		}
		if rpcCalls != 0 {
			t.Fatalf("rpcCalls = %d after rejected txs, want 0", rpcCalls)
		}

		logs := captureLogs(t, func() {
			txid, err := client.SendRawTransaction(txV10Hex)
			if err != nil {
				t.Fatalf("SendRawTransaction(v10): %v", err)
			}
			if txid != wantRPCResult {
				t.Fatalf("txid = %s, want %s", txid, wantRPCResult)
			}
		})
		if rpcCalls != 1 {
			t.Fatalf("rpcCalls = %d after v10 tx, want 1", rpcCalls)
		}
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("unexpected guard log for v10 tx: %s", logs)
		}
	})

	t.Run("btc and doge never enforce or log mvc version guard", func(t *testing.T) {
		prevGlobal := config.GlobalConfig
		config.GlobalConfig = &config.Config{
			Chain: config.ChainMVC,
			MVCBroadcastVersionGuard: config.MVCBroadcastVersionGuardConfig{
				Mode:       "enforce",
				MinVersion: 10,
			},
		}
		t.Cleanup(func() { config.GlobalConfig = prevGlobal })

		for _, chain := range []string{config.ChainBTC, config.ChainDOGE} {
			t.Run(chain, func(t *testing.T) {
				rpcCalls := 0
				server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
				defer server.Close()

				client := newTestTxDetailClient(t, server.URL, chain)
				client.cfg.MVCBroadcastVersionGuard = config.MVCBroadcastVersionGuardConfig{
					Mode:       "enforce",
					MinVersion: 10,
				}

				for _, rawHex := range []string{txV1Hex, txV2P2PKHHex} {
					logs := captureLogs(t, func() {
						txid, err := client.SendRawTransaction(rawHex)
						if err != nil {
							t.Fatalf("%s SendRawTransaction unexpected error: %v", chain, err)
						}
						if txid != wantRPCResult {
							t.Fatalf("%s txid = %s, want %s", chain, txid, wantRPCResult)
						}
					})
					if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
						t.Fatalf("%s unexpectedly logged MVC version guard: %s", chain, logs)
					}
				}
				if rpcCalls != 2 {
					t.Fatalf("%s rpcCalls = %d, want 2", chain, rpcCalls)
				}
			})
		}
	})
}

func TestSendRawTransactionFallsBackToGlobalConfigWhenClientCfgNil(t *testing.T) {
	txV2Hex, _ := buildBroadcastTestTxHex(t, 2, true)
	wantRPCResult := strings.Repeat("b", 64)

	t.Run("global config mvc enforce rejects v2", func(t *testing.T) {
		rpcCalls := 0
		server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
		defer server.Close()

		prevGlobal := config.GlobalConfig
		config.GlobalConfig = &config.Config{
			Chain: config.ChainMVC,
			MVCBroadcastVersionGuard: config.MVCBroadcastVersionGuardConfig{
				Mode:       "enforce",
				MinVersion: 10,
			},
		}
		t.Cleanup(func() { config.GlobalConfig = prevGlobal })

		client := newTestTxDetailClient(t, server.URL, config.ChainMVC)
		client.cfg = nil

		logs := captureLogs(t, func() {
			_, err := client.SendRawTransaction(txV2Hex)
			if err == nil || !strings.Contains(err.Error(), "unsupported MVC transaction version") {
				t.Fatalf("err = %v, want unsupported MVC transaction version", err)
			}
		})
		if rpcCalls != 0 {
			t.Fatalf("rpcCalls = %d, want 0", rpcCalls)
		}
		if strings.Contains(logs, txV2Hex) {
			t.Fatalf("logs leaked rawTx: %s", logs)
		}
	})

	t.Run("global config btc allows v2", func(t *testing.T) {
		rpcCalls := 0
		server := newSendRawTxRPCServer(t, wantRPCResult, &rpcCalls)
		defer server.Close()

		prevGlobal := config.GlobalConfig
		config.GlobalConfig = &config.Config{
			Chain: config.ChainBTC,
			MVCBroadcastVersionGuard: config.MVCBroadcastVersionGuardConfig{
				Mode:       "enforce",
				MinVersion: 10,
			},
		}
		t.Cleanup(func() { config.GlobalConfig = prevGlobal })

		client := newTestTxDetailClient(t, server.URL, config.ChainBTC)
		client.cfg = nil

		logs := captureLogs(t, func() {
			txid, err := client.SendRawTransaction(txV2Hex)
			if err != nil {
				t.Fatalf("SendRawTransaction: %v", err)
			}
			if txid != wantRPCResult {
				t.Fatalf("txid = %s, want %s", txid, wantRPCResult)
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

func TestCheckMVCBroadcastVersionPassesThroughInvalidOrShortHex(t *testing.T) {
	guard := config.MVCBroadcastVersionGuardConfig{Mode: "enforce", MinVersion: 10}
	for _, rawHex := range []string{"", "not-hex", "0100", "deadbeef", "01000000010000000000"} {
		logs := captureLogs(t, func() {
			if err := CheckMVCBroadcastVersion("/test", rawHex, guard); err != nil {
				t.Fatalf("CheckMVCBroadcastVersion(%q) = %v, want nil pass-through", rawHex, err)
			}
		})
		if strings.Contains(logs, "[MVC-VERSION-GUARD]") {
			t.Fatalf("CheckMVCBroadcastVersion(%q) unexpectedly logged: %s", rawHex, logs)
		}
	}
}
