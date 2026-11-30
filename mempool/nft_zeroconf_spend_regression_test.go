package mempool

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/metaid/utxo_indexer/blockchain"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func loadFixtureTx(t *testing.T, path string) *wire.MsgTx {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("decode fixture %s: %v", path, err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatalf("deserialize fixture %s: %v", path, err)
	}
	return tx
}

func newTestManager(t *testing.T) *NftMempoolManager {
	t.Helper()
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
	t.Cleanup(m.Stop)
	return m
}

// Regression test with real mainnet txs: the settle tx 3f4954… created NFT
// output :1 in mempool; the transfer tx aff1958f… spent it one minute later,
// still in mempool. The income row carries
// CodeHash@Genesis@sensibleId@TokenIndex@Index@…, but GetByNftUTXO used to
// parse it without sensibleId, so the spend row recorded Index=tokenIndex
// (":1531" instead of ":1") and the stale outpoint was never excluded.
func TestMempoolSpendOfZeroConfNftRecordsCorrectOutpoint(t *testing.T) {
	config.GlobalConfig = &config.Config{}
	config.GlobalConfig.RPC.Chain = "mvc"

	m := newTestManager(t)
	ts := time.Now().Unix()

	settle := loadFixtureTx(t, "testdata/nft_settle_3f4954.hex")
	if isNft, err := m.processNftOutputs(settle, ts); err != nil || !isNft {
		t.Fatalf("processNftOutputs settle: isNft=%v err=%v", isNft, err)
	}
	if err := m.processNftInputs(settle, ts); err != nil {
		t.Fatalf("processNftInputs settle: %v", err)
	}

	transfer := loadFixtureTx(t, "testdata/nft_transfer_aff1958f.hex")
	if isNft, err := m.processNftOutputs(transfer, ts); err != nil || !isNft {
		t.Fatalf("processNftOutputs transfer: isNft=%v err=%v", isNft, err)
	}
	if err := m.processNftInputs(transfer, ts); err != nil {
		t.Fatalf("processNftInputs transfer: %v", err)
	}

	const (
		codeHash  = "e205939ad9956673ce7da9fbd40514b30f66dc35"
		genesis   = "005d69cba8c80e6978157e146f998c21288a9d49"
		settleTx  = "3f49545609e320c1d5ad2c97b5a3c69664014bc999178c75e04cb622bd33100a"
		buyerAddr = "1DxeJ7pxqT7hyKNoVR16nKMLjo2G2tx81Q"
	)
	wantOutpoint := settleTx + ":1"

	_, spendList, err := m.GetNftUTXOsByCodeHashGenesis(codeHash, genesis)
	if err != nil {
		t.Fatalf("GetNftUTXOsByCodeHashGenesis: %v", err)
	}
	found := false
	for _, u := range spendList {
		if u.TxID+":"+u.Index == wantOutpoint {
			found = true
		}
		if u.TxID+":"+u.Index == settleTx+":1531" {
			t.Fatalf("spend row has shifted index :1531 (old parsing bug): %+v", u)
		}
	}
	if !found {
		t.Fatalf("spend list missing %s: %+v", wantOutpoint, spendList)
	}

	_, addrSpend, err := m.GetNftUTXOsByAddress(buyerAddr, codeHash, genesis)
	if err != nil {
		t.Fatalf("GetNftUTXOsByAddress: %v", err)
	}
	found = false
	for _, u := range addrSpend {
		if u.TxID+":"+u.Index == wantOutpoint {
			found = true
		}
	}
	if !found {
		t.Fatalf("address spend list missing %s: %+v", wantOutpoint, addrSpend)
	}
}

// blockOutputToNftUtxo must build sell entries from the sell info (seller
// address, token coordinates) instead of dereferencing the nil nftInfo.
func TestBlockOutputToNftUtxo(t *testing.T) {
	config.GlobalConfig = &config.Config{}
	config.GlobalConfig.RPC.Chain = "mvc"

	fund := loadFixtureTx(t, "testdata/nft_sellfund_e72544.hex")
	sellScript := hex.EncodeToString(fund.TxOut[0].PkScript)
	nftInfo, sellInfo, sellFtInfo, ct, err := blockchain.ParseContractNftInfo(sellScript, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("ParseContractNftInfo sell: %v", err)
	}
	if ct != "nft_sell" {
		t.Fatalf("contract type = %q, want nft_sell", ct)
	}
	if nftInfo != nil {
		t.Fatal("nftInfo should be nil for sell outputs")
	}
	u := blockOutputToNftUtxo("e72544224a8646c7bea7dfcfbbec2d4315781e9ef5aac6b1ba882bacdff6862b", 0, "contractaddr", "546", nftInfo, sellInfo, sellFtInfo, ct)
	if u == nil {
		t.Fatal("blockOutputToNftUtxo returned nil for nft_sell")
	}
	if u.CodeHash != "e205939ad9956673ce7da9fbd40514b30f66dc35" {
		t.Fatalf("codeHash = %q", u.CodeHash)
	}
	if u.Genesis != "005d69cba8c80e6978157e146f998c21288a9d49" {
		t.Fatalf("genesis = %q", u.Genesis)
	}
	if u.TokenIndex != "1531" {
		t.Fatalf("tokenIndex = %q, want 1531", u.TokenIndex)
	}
	if u.Address != "1DxeJ7pxqT7hyKNoVR16nKMLjo2G2tx81Q" {
		t.Fatalf("address = %q, want seller 1DxeJ7pxqT7hyKNoVR16nKMLjo2G2tx81Q", u.Address)
	}

	// plain NFT script → fields from nftInfo
	settle := loadFixtureTx(t, "testdata/nft_settle_3f4954.hex")
	nftScriptHex := hex.EncodeToString(settle.TxOut[1].PkScript)
	nftInfo2, sellInfo2, sellFtInfo2, ct2, err := blockchain.ParseContractNftInfo(nftScriptHex, &chaincfg.MainNetParams)
	if err != nil || ct2 != "nft" {
		t.Fatalf("ParseContractNftInfo nft: ct=%q err=%v", ct2, err)
	}
	u2 := blockOutputToNftUtxo("txid", 1, "owneraddr", "4101", nftInfo2, sellInfo2, sellFtInfo2, ct2)
	if u2 == nil {
		t.Fatal("blockOutputToNftUtxo returned nil for nft")
	}
	if u2.TokenIndex != "1531" || u2.Address != "owneraddr" || u2.CodeHash != "e205939ad9956673ce7da9fbd40514b30f66dc35" {
		t.Fatalf("nft utxo wrong: %+v", u2)
	}

	// nil infos → nil, no panic
	if u3 := blockOutputToNftUtxo("txid", 0, "a", "1", nil, nil, nil, "nft"); u3 != nil {
		t.Fatalf("expected nil for nil nftInfo, got %+v", u3)
	}
	if u4 := blockOutputToNftUtxo("txid", 0, "a", "1", nil, nil, nil, "nft_sell"); u4 != nil {
		t.Fatalf("expected nil for nil sellInfo, got %+v", u4)
	}
	if u5 := blockOutputToNftUtxo("txid", 0, "a", "1", nil, nil, nil, "nft_sell_ft"); u5 != nil {
		t.Fatalf("expected nil for nil sellFtInfo, got %+v", u5)
	}
	if u6 := blockOutputToNftUtxo("txid", 0, "a", "1", nil, nil, nil, "unknown"); u6 != nil {
		t.Fatalf("expected nil for unknown type, got %+v", u6)
	}
}
