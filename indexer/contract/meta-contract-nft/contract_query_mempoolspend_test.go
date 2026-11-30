package indexer

import (
	"testing"

	"github.com/metaid/utxo_indexer/common"
)

// stubNftMempool implements NftMempoolManager with configurable income/spend
// rows; everything else returns empty.
type stubNftMempool struct {
	income, spend         []common.NftUtxo
	sellIncome, sellSpend []common.NftUtxo
}

func (s *stubNftMempool) GetNftUTXOsByAddress(address, codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return s.income, s.spend, nil
}
func (s *stubNftMempool) GetNftUTXOsByCodeHashGenesis(codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return s.income, s.spend, nil
}
func (s *stubNftMempool) GetSellNftUTXOsByAddress(address, codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return s.sellIncome, s.sellSpend, nil
}
func (s *stubNftMempool) GetSellNftUTXOsByCodeHashGenesis(codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return s.sellIncome, s.sellSpend, nil
}
func (s *stubNftMempool) GetSellFtNftUTXOsByAddress(address, codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return nil, nil, nil
}
func (s *stubNftMempool) GetSellFtNftUTXOsByCodeHashGenesis(codeHash, genesis string) ([]common.NftUtxo, []common.NftUtxo, error) {
	return nil, nil, nil
}
func (s *stubNftMempool) GetNftInfo(codeHash, genesis, tokenIndex string) (*common.NftInfoModel, error) {
	return &common.NftInfoModel{}, nil
}
func (s *stubNftMempool) GetMempoolAddressNftSpendMap(address string) (map[string]string, error) {
	return nil, nil
}
func (s *stubNftMempool) GetMempoolCodeHashGenesisNftSpendMap(codeHashGenesis string) (map[string]string, error) {
	return nil, nil
}
func (s *stubNftMempool) GetMempoolGenesisUtxo(outpoint string) (*common.NftUtxo, error) {
	return nil, nil
}
func (s *stubNftMempool) GetMempoolAddressNftIncomeMap(address string) map[string]string {
	return nil
}
func (s *stubNftMempool) GetMempoolAddressNftIncomeValidMap(address string) map[string]string {
	return nil
}

func mpUtxo(txid, index, tokenIndex string) common.NftUtxo {
	return common.NftUtxo{
		TxID: txid, Index: index, Address: "1TestAddr",
		CodeHash: "aabbcc", Genesis: "ddeeff", TokenIndex: tokenIndex,
		Value: "546", TokenSupply: "100", MetaTxId: "meta", MetaOutputIndex: "0",
	}
}

// A mempool income outpoint that is already spent — either by the mempool
// spend list itself or by the confirmed spend store — must not be returned by
// any of the four query functions; an unspent mempool income must be kept.
func TestMempoolIncomeAlreadySpentIsExcluded(t *testing.T) {
	dir := t.TempDir()
	idx, _ := newTestStores(t, dir)

	const addr = "1TestAddr"
	stub := &stubNftMempool{
		income: []common.NftUtxo{
			mpUtxo("xtx", "0", "1"), // spent in mempool spend list
			mpUtxo("ytx", "0", "2"), // spent in confirmed spend store
			mpUtxo("ztx", "0", "3"), // unspent — must be returned
		},
		spend: []common.NftUtxo{mpUtxo("xtx", "0", "1")},
		sellIncome: []common.NftUtxo{
			mpUtxo("xsell", "0", "1"),
			mpUtxo("ysell", "0", "2"),
			mpUtxo("zsell", "0", "3"),
		},
		sellSpend: []common.NftUtxo{mpUtxo("xsell", "0", "1")},
	}
	idx.SetMempoolManager(stub)

	// confirmed spend stores: ytx:0 (plain) and ysell:0 (sell) already spent in a block
	if err := idx.addressNftSpendStore.Set([]byte(addr), []byte("ytx@0@aabbcc@ddeeff@s@2@546@100@meta@0@100@usedtx")); err != nil {
		t.Fatal(err)
	}
	if err := idx.codeHashGenesisNftSpendStore.Set([]byte("aabbcc@ddeeff"), []byte("ytx@0@"+addr+"@2@546@100@usedtx")); err != nil {
		t.Fatal(err)
	}
	if err := idx.addressSellNftSpendStore.Set([]byte(addr), []byte("ysell@0@aabbcc@ddeeff@s@2@546@100@meta@0@100@usedtx")); err != nil {
		t.Fatal(err)
	}
	if err := idx.codeHashGenesisSellNftSpendStore.Set([]byte("aabbcc@ddeeff"), []byte("ysell@0@"+addr+"@2@546@100@usedtx")); err != nil {
		t.Fatal(err)
	}

	hasUtxo := func(list []*NftUTXO, txid string) bool {
		for _, u := range list {
			if u.Txid == txid {
				return true
			}
		}
		return false
	}
	hasSell := func(list []*NftSellUTXO, txid string) bool {
		for _, u := range list {
			if u.Txid == txid {
				return true
			}
		}
		return false
	}

	// 1. GetNftUTXOsByAddress
	utxos, _, _, err := idx.GetNftUTXOsByAddress(addr, "", "", 0, 100)
	if err != nil {
		t.Fatalf("GetNftUTXOsByAddress: %v", err)
	}
	if hasUtxo(utxos, "xtx") {
		t.Fatal("GetNftUTXOsByAddress returned xtx (spent in mempool)")
	}
	if hasUtxo(utxos, "ytx") {
		t.Fatal("GetNftUTXOsByAddress returned ytx (spent in confirmed store)")
	}
	if !hasUtxo(utxos, "ztx") {
		t.Fatal("GetNftUTXOsByAddress missing unspent ztx")
	}

	// 2. GetNftUTXOsByCodeHashGenesis
	utxos2, err := idx.GetNftUTXOsByCodeHashGenesis("aabbcc", "ddeeff", false, 0, false, 0, false, 0)
	if err != nil {
		t.Fatalf("GetNftUTXOsByCodeHashGenesis: %v", err)
	}
	if hasUtxo(utxos2, "xtx") {
		t.Fatal("GetNftUTXOsByCodeHashGenesis returned xtx (spent in mempool)")
	}
	if hasUtxo(utxos2, "ytx") {
		t.Fatal("GetNftUTXOsByCodeHashGenesis returned ytx (spent in confirmed store)")
	}
	if !hasUtxo(utxos2, "ztx") {
		t.Fatal("GetNftUTXOsByCodeHashGenesis missing unspent ztx")
	}

	// 3. GetNftSellUTXOsByAddress
	sells, _, _, err := idx.GetNftSellUTXOsByAddress(addr, "", "", 0, 100)
	if err != nil {
		t.Fatalf("GetNftSellUTXOsByAddress: %v", err)
	}
	if hasSell(sells, "xsell") {
		t.Fatal("GetNftSellUTXOsByAddress returned xsell (spent in mempool)")
	}
	if hasSell(sells, "ysell") {
		t.Fatal("GetNftSellUTXOsByAddress returned ysell (spent in confirmed store)")
	}
	if !hasSell(sells, "zsell") {
		t.Fatal("GetNftSellUTXOsByAddress missing unspent zsell")
	}

	// 4. GetNftSellUTXOsByCodeHashGenesis
	sells2, err := idx.GetNftSellUTXOsByCodeHashGenesis("aabbcc", "ddeeff", false, 0, false, 0, false, 0)
	if err != nil {
		t.Fatalf("GetNftSellUTXOsByCodeHashGenesis: %v", err)
	}
	if hasSell(sells2, "xsell") {
		t.Fatal("GetNftSellUTXOsByCodeHashGenesis returned xsell (spent in mempool)")
	}
	if hasSell(sells2, "ysell") {
		t.Fatal("GetNftSellUTXOsByCodeHashGenesis returned ysell (spent in confirmed store)")
	}
	if !hasSell(sells2, "zsell") {
		t.Fatal("GetNftSellUTXOsByCodeHashGenesis missing unspent zsell")
	}
}
