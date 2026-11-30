package mempool

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// Regression test for the "pebble: closed" crash loop:
// CleanAllMempool must recreate ALL mempool stores (incl. the 4 sell-ft ones).
// After a rebuild, processing mempool txs must not panic and rows must land in the right stores.
func TestNftCleanAllMempoolRecreatesAllStores(t *testing.T) {
	config.GlobalConfig = &config.Config{}
	config.GlobalConfig.RPC.Chain = "btc" // keep txid derivation simple and deterministic

	dir := t.TempDir()
	params := config.AutoConfigure(config.SystemResources{CPUCores: 2, MemoryGB: 1, ShardCount: 1})
	mkStore := func(name string) *storage.PebbleStore {
		st, err := storage.NewPebbleStore(params, dir+"/cs_"+name, storage.StoreTypeContractNFTUTXO, 1)
		if err != nil {
			t.Fatalf("store %s: %v", name, err)
		}
		return st
	}
	m := NewNftMempoolManager(dir, mkStore("utxo"), mkStore("info"), mkStore("summary"), mkStore("genesis"), mkStore("genesisout"), mkStore("genesisutxo"), &chaincfg.MainNetParams, "")
	if m == nil {
		t.Fatal("NewNftMempoolManager returned nil")
	}
	defer m.Stop()

	if err := m.CleanAllMempool(); err != nil {
		t.Fatalf("CleanAllMempool: %v", err)
	}

	ts := time.Now().Unix()

	// --- tx1: plain NFT output + an input spending some outpoint (plain-NFT case) ---
	nftScript, err := hex.DecodeString(testNftScriptHex)
	if err != nil {
		t.Fatal(err)
	}
	tx1 := wire.NewMsgTx(wire.TxVersion)
	tx1.AddTxIn(wire.NewTxIn(wire.NewOutPoint(fakeHash(1), 0), nil, nil))
	tx1.AddTxOut(wire.NewTxOut(546, nftScript))
	if _, err := m.processNftOutputs(tx1, ts); err != nil {
		t.Fatalf("processNftOutputs plain nft: %v", err)
	}
	if err := m.processNftInputs(tx1, ts); err != nil {
		t.Fatalf("processNftInputs plain nft: %v", err)
	}

	// --- tx2: nft_sell_ft (proto-102) output ---
	sellFtScript, err := hex.DecodeString(testProto102ScriptHex)
	if err != nil {
		t.Fatal(err)
	}
	tx2 := wire.NewMsgTx(wire.TxVersion)
	tx2.AddTxIn(wire.NewTxIn(wire.NewOutPoint(fakeHash(2), 0), nil, nil))
	tx2.AddTxOut(wire.NewTxOut(546, sellFtScript))
	isNft, err := m.processNftOutputs(tx2, ts)
	if err != nil {
		t.Fatalf("processNftOutputs sell-ft: %v", err)
	}
	if !isNft {
		t.Fatal("proto-102 output not indexed as nft tx")
	}
	tx2id := tx1outpointID(tx2)

	// row must be in the sell-ft income store
	addr, codeHash, genesis, tokenIndex, price, contractAddr, txID, index, _, err :=
		m.mempoolAddressSellFtNftIncomeStore.GetByNftSellUTXO(tx2id + ":0")
	if err != nil {
		t.Fatalf("sell-ft row missing from mempool sell-ft income store: %v", err)
	}
	if addr == "" || codeHash == "" || genesis == "" || tokenIndex == "" || price == "" || contractAddr == "" || txID == "" || index == "" {
		t.Fatalf("sell-ft row incomplete: addr=%q codeHash=%q price=%q contractAddr=%q", addr, codeHash, price, contractAddr)
	}

	// --- tx3: input spending the sell-ft utxo (sell-listing spend case) ---
	tx3 := wire.NewMsgTx(wire.TxVersion)
	var h chainhash.Hash
	copy(h[:], mustDecodeHash(t, tx2id))
	tx3.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 0), p2pkhScript(t), nil))
	tx3.AddTxOut(wire.NewTxOut(546, p2pkhScript(t)))
	if err := m.processNftInputs(tx3, ts); err != nil {
		t.Fatalf("processNftInputs sell-ft spend: %v", err)
	}

	// spend row recorded in sell-ft spend store
	_, _, _, _, _, _, _, _, _, err2 := m.mempoolAddressSellFtNftSpendStore.GetByNftSellUTXO(tx2id + ":0")
	if err2 != nil {
		t.Fatalf("sell-ft spend row missing: %v", err2)
	}

	// --- tx4: plain-NFT utxo spend: seed mempool income then spend it ---
	tx1id := tx1outpointID(tx1)
	tx4 := wire.NewMsgTx(wire.TxVersion)
	var h4 chainhash.Hash
	copy(h4[:], mustDecodeHash(t, tx1id))
	tx4.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h4, 0), nftScript, nil))
	tx4.AddTxOut(wire.NewTxOut(546, p2pkhScript(t)))
	if err := m.processNftInputs(tx4, ts); err != nil {
		t.Fatalf("processNftInputs plain-nft spend: %v", err)
	}
}

func fakeHash(n byte) *chainhash.Hash {
	var h chainhash.Hash
	h[0] = n
	return &h
}

func tx1outpointID(tx *wire.MsgTx) string {
	return tx.TxHash().String()
}

func mustDecodeHash(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode txid: %v", err)
	}
	// reverse for internal byte order
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return b
}

func p2pkhScript(t *testing.T) []byte {
	t.Helper()
	s, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_DUP).AddOp(txscript.OP_HASH160).
		AddData(make([]byte, 20)).
		AddOp(txscript.OP_EQUALVERIFY).AddOp(txscript.OP_CHECKSIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	return s
}
