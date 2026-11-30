package mempool

import (
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/config"
)

// Regression test: the relist transfer 8f90996f… spends outpoint
// 0c13e5a4…:1 — the NFT output of the confirmed settle tx 0c13e5a4…. That tx
// has exactly one NFT part in contractNftUtxoStore, sitting at vout 1, so the
// positional guard len(parts) > index (1 > 1 == false) used to skip the whole
// lookup and the mempool spend was never recorded.
func TestMempoolSpendOfConfirmedNftAtHighVout(t *testing.T) {
	config.GlobalConfig = &config.Config{}
	config.GlobalConfig.RPC.Chain = "mvc"

	m := newTestManager(t)
	ts := time.Now().Unix()

	const (
		settleTx  = "0c13e5a43ac1a42418c79807fa64c587f02de8e5fd8498d3fde2467eaa5e0359"
		codeHash  = "e205939ad9956673ce7da9fbd40514b30f66dc35"
		genesis   = "ec3efc54467bba3c7d4da63aaa7cd899102ded0b"
		ownerAddr = "1DDNTxYZqGAAtV8ckAYpSSjD5ufPjQVbPr"
	)
	// exact production value from /db/nft/utxo?tx=0c13e5a4… on the .120 indexer
	storeValue := ",1DDNTxYZqGAAtV8ckAYpSSjD5ufPjQVbPr@e205939ad9956673ce7da9fbd40514b30f66dc35@ec3efc54467bba3c7d4da63aaa7cd899102ded0b@b61c47952a4a2f16e6c9dd1a241617b2bf7d08ecea7339a59ee3af113dcc2fb100000000@4@1@546@5@351194bb1d9b8ad134f4eee8db97c7955c5f368990445a34aeca72e1ca0b7fdd@0@200703@nft"
	if err := m.contractNftUtxoStore.Set([]byte(settleTx), []byte(storeValue)); err != nil {
		t.Fatalf("seed contractNftUtxoStore: %v", err)
	}

	transfer := loadFixtureTx(t, "testdata/tx_8f90996f_relist_transfer.hex")
	if isNft, err := m.processNftOutputs(transfer, ts); err != nil || !isNft {
		t.Fatalf("processNftOutputs transfer: isNft=%v err=%v", isNft, err)
	}
	if err := m.processNftInputs(transfer, ts); err != nil {
		t.Fatalf("processNftInputs transfer: %v", err)
	}

	wantOutpoint := settleTx + ":1"

	_, spendList, err := m.GetNftUTXOsByCodeHashGenesis(codeHash, genesis)
	if err != nil {
		t.Fatalf("GetNftUTXOsByCodeHashGenesis: %v", err)
	}
	found := false
	for _, u := range spendList {
		if u.TxID+":"+u.Index == wantOutpoint {
			found = true
			if u.TokenIndex != "4" {
				t.Fatalf("spend row tokenIndex = %q, want 4: %+v", u.TokenIndex, u)
			}
		}
	}
	if !found {
		t.Fatalf("codeHash@genesis spend list missing %s: %+v", wantOutpoint, spendList)
	}

	_, addrSpend, err := m.GetNftUTXOsByAddress(ownerAddr, codeHash, genesis)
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
