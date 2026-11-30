package mempool

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func newTestFtManager(t *testing.T) *FtMempoolManager {
	t.Helper()
	dir := t.TempDir()
	params := config.AutoConfigure(config.SystemResources{CPUCores: 2, MemoryGB: 1, ShardCount: 1})
	mkStore := func(name string) *storage.PebbleStore {
		st, err := storage.NewPebbleStore(params, dir+"/cs_"+name, storage.StoreTypeContractFTUTXO, 1)
		if err != nil {
			t.Fatalf("store %s: %v", name, err)
		}
		return st
	}
	m := NewFtMempoolManager(dir, mkStore("utxo"), mkStore("info"), mkStore("genesis"), mkStore("genesisout"), mkStore("genesisutxo"), &chaincfg.MainNetParams, "")
	if m == nil {
		t.Fatal("NewFtMempoolManager returned nil")
	}
	t.Cleanup(m.Stop)
	return m
}

// Regression test: a confirmed FT output at vout 2 of a 2-part store row must
// be recorded as spent when a 0-conf tx spends it. The positional guard
// len(parts) > vout (2 > 2 == false) used to skip the lookup entirely.
func TestMempoolSpendOfConfirmedFtAtHighVout(t *testing.T) {
	config.GlobalConfig = &config.Config{}
	config.GlobalConfig.RPC.Chain = "mvc"

	m := newTestFtManager(t)
	ts := time.Now().Unix()

	const (
		settleTx  = "7605cdbc343da7ba460fb45c4735cf4851cbd9caea5f70ad0253398b9fa9c43d"
		ownerAddr = "12MehRMSmzAVJENQLFAm7qBFw56ndfhZGb"
	)
	// exact production value from the .120 ft-utxo-indexer contractFtUtxoStore
	storeValue := ",1DDNTxYZqGAAtV8ckAYpSSjD5ufPjQVbPr@c9cc7bbd1010b44873959a8b1a2bcedeb62302b7@74d70a6ef704fb932e5f1ffbb9966da94f465c20@85950ea88a76ecd82c0238b7387f73817c729a984c9fc9314457d04558b88a4900000000@10000@0@546@200568@ft,12MehRMSmzAVJENQLFAm7qBFw56ndfhZGb@c9cc7bbd1010b44873959a8b1a2bcedeb62302b7@74d70a6ef704fb932e5f1ffbb9966da94f465c20@85950ea88a76ecd82c0238b7387f73817c729a984c9fc9314457d04558b88a4900000000@400@2@546@200568@ft"
	if err := m.contractFtUtxoStore.Set([]byte(settleTx), []byte(storeValue)); err != nil {
		t.Fatalf("seed contractFtUtxoStore: %v", err)
	}

	// synthetic tx: single input spending 7605cdbc…:2, one P2PKH output
	hash, err := chainhash.NewHashFromStr(settleTx)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(hash, 2), nil, nil))
	pkScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_DUP).AddOp(txscript.OP_HASH160).
		AddData(make([]byte, 20)).AddOp(txscript.OP_EQUALVERIFY).AddOp(txscript.OP_CHECKSIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	tx.AddTxOut(wire.NewTxOut(500, pkScript))

	if _, err := m.processFtOutputs(tx, ts); err != nil {
		t.Fatalf("processFtOutputs: %v", err)
	}
	if err := m.processFtInputs(tx, ts); err != nil {
		t.Fatalf("processFtInputs: %v", err)
	}

	_, spendList, err := m.GetFtUTXOsByAddress(ownerAddr, "", "")
	if err != nil {
		t.Fatalf("GetFtUTXOsByAddress: %v", err)
	}
	wantOutpoint := settleTx + ":2"
	found := false
	for _, u := range spendList {
		if u.TxID+":"+u.Index == wantOutpoint {
			found = true
			if u.Amount != "400" {
				t.Fatalf("spend row amount = %q, want 400: %+v", u.Amount, u)
			}
		}
	}
	if !found {
		t.Fatalf("address FT spend list missing %s: %+v", wantOutpoint, spendList)
	}
}
