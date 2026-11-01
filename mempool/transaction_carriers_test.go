package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
)

// TestProcessCarriersMarksUnconfirmedReveal verifies the hard requirement of
// the 2026-10-28 incident fix: a broadcast-but-unconfirmed MRC20 reveal tx
// gets its 546-sat outputs marked as carriers immediately at ZMQ ingest.
func TestProcessCarriersMarksUnconfirmedReveal(t *testing.T) {
	oldConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		ZMQAddress: []string{"tcp://127.0.0.1:28333"},
		RPC:        config.RPCConfig{Chain: "btc"},
	}
	defer func() { config.GlobalConfig = oldConfig }()

	utxoStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeUTXO, 2)
	if err != nil {
		t.Fatalf("NewPebbleStore utxo: %v", err)
	}
	defer utxoStore.Close()
	carrierStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore carrier: %v", err)
	}
	defer carrierStore.Close()

	// Inputs: a 546-sat commit carrier (recorded) and a plain funding output.
	// Rows are keyed by the prevout hash's hex string, exactly as the indexer
	// stores them.
	newHash := func(s string) chainhash.Hash {
		h := chainhash.Hash{}
		copy(h[:], []byte(s))
		return h
	}
	commitHash := newHash("commit-tx")
	fundingHash := newHash("funding-tx")
	commitKey, fundingKey := commitHash.String(), fundingHash.String()
	if err := utxoStore.Set([]byte(commitKey), []byte("addr-a@546@1700@0")); err != nil {
		t.Fatalf("seed commit row: %v", err)
	}
	if err := utxoStore.Set([]byte(fundingKey), []byte("addr-b@1270@1700@0")); err != nil {
		t.Fatalf("seed funding row: %v", err)
	}
	commitEntry := inscription.Entry{ID: commitKey + "i0", Kind: inscription.KindOrdinal, SatOffset: 0}
	if err := carrierStore.Set([]byte(commitKey+":0"), []byte(inscription.EncodeEntries([]inscription.Entry{commitEntry}))); err != nil {
		t.Fatalf("seed commit carrier: %v", err)
	}
	gate := storage.NewBloomGate()
	if err := gate.BuildFrom(carrierStore); err != nil {
		t.Fatalf("build gate: %v", err)
	}

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: commitHash, Index: 0}})
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: fundingHash, Index: 0}})
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x76, 0xa9, 0x14}))
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x76, 0xa9, 0x14}))
	tx.TxIn[1].Witness = wire.TxWitness{[]byte("dummy stack item"), buildMetaIDMRC20RevealScript(t)}

	m := &MempoolManager{utxoStore: utxoStore, carrierStore: carrierStore, carrierGate: gate}
	m.processCarriers(tx)

	txid := tx.TxHash().String()
	key0, key1 := txid+":0", txid+":1"

	carriers := map[string][]inscription.Entry{}
	for _, key := range []string{key0, key1} {
		raw, err := carrierStore.Get([]byte(key))
		if err != nil {
			t.Fatalf("carrier record %s missing: %v", key, err)
		}
		carriers[key] = inscription.DecodeEntries(string(raw))
	}
	if got := carriers[key0]; len(got) != 1 || got[0] != commitEntry {
		t.Errorf("%s = %+v, want inherited commit carrier", key0, got)
	}
	want := inscription.Entry{ID: txid + "i1", Kind: inscription.KindMRC20Carrier, SatOffset: 0}
	if got := carriers[key1]; len(got) != 1 || got[0] != want {
		t.Errorf("%s = %+v, want %v", key1, got, want)
	}
}

// buildMetaIDMRC20RevealScript assembles a minimal MetaID envelope with an
// MRC20 transfer path: OP_0 OP_IF "metaid" "bc1ptest:/ft/mrc20/transfer"
// "application/json" "{}" OP_ENDIF.
func buildMetaIDMRC20RevealScript(t *testing.T) []byte {
	t.Helper()
	script := []byte{0x00, 0x63, 0x06, 'm', 'e', 't', 'a', 'i', 'd'}
	addr := []byte("bc1ptest:/ft/mrc20/transfer")
	script = append(script, byte(len(addr)))
	script = append(script, addr...)
	mime := []byte("application/json")
	script = append(script, byte(len(mime)))
	script = append(script, mime...)
	script = append(script, 0x02, '{', '}')
	script = append(script, 0x68)
	return script
}

// TestProcessCarriersSkipsPlainTxs verifies transactions with no envelopes and
// no carrier inputs write nothing.
func TestProcessCarriersSkipsPlainTxs(t *testing.T) {
	oldConfig := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		ZMQAddress: []string{"tcp://127.0.0.1:28333"},
		RPC:        config.RPCConfig{Chain: "btc"},
	}
	defer func() { config.GlobalConfig = oldConfig }()

	utxoStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeUTXO, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore utxo: %v", err)
	}
	defer utxoStore.Close()
	carrierStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore carrier: %v", err)
	}
	defer carrierStore.Close()

	tx := wire.NewMsgTx(2)
	prevHash := chainhash.Hash{}
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: prevHash, Index: 0}})
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x76, 0xa9, 0x14}))

	m := &MempoolManager{utxoStore: utxoStore, carrierStore: carrierStore}
	m.processCarriers(tx)

	raw, err := carrierStore.Get([]byte(tx.TxHash().String() + ":0"))
	if err == nil && len(inscription.DecodeEntries(string(raw))) > 0 {
		t.Fatalf("plain tx should not be marked, got %q", string(raw))
	}
}
