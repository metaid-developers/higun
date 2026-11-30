package indexer

import (
	"strings"
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

func newTestStores(t *testing.T, dataDir string) (*ContractNftIndexer, func()) {
	t.Helper()
	params := config.IndexerParams{WorkerCount: 1, BatchSize: 100}
	mk := func(st storage.StoreType) *storage.PebbleStore {
		store, err := storage.NewPebbleStore(params, dataDir, st, 1)
		if err != nil {
			t.Fatalf("new store %v: %v", st, err)
		}
		return store
	}
	idx := NewContractNftIndexer(params,
		mk(storage.StoreTypeContractNFTUTXO),
		mk(storage.StoreTypeAddressNFTIncome),
		mk(storage.StoreTypeAddressNFTSpend),
		mk(storage.StoreTypeCodeHashGenesisNFTIncome),
		mk(storage.StoreTypeCodeHashGenesisNFTSpend),
		mk(storage.StoreTypeAddressSellNFTIncome),
		mk(storage.StoreTypeAddressSellNFTSpend),
		mk(storage.StoreTypeCodeHashGenesisSellNFTIncome),
		mk(storage.StoreTypeCodeHashGenesisSellNFTSpend),
		mk(storage.StoreTypeAddressSellFtNFTIncome),
		mk(storage.StoreTypeAddressSellFtNFTSpend),
		mk(storage.StoreTypeCodeHashGenesisSellFtNFTIncome),
		mk(storage.StoreTypeCodeHashGenesisSellFtNFTSpend),
		mk(storage.StoreTypeContractNFTInfo),
		mk(storage.StoreTypeContractNFTSummaryInfo),
		mk(storage.StoreTypeContractNFTGenesis),
		mk(storage.StoreTypeContractNFTGenesisOutput),
		mk(storage.StoreTypeContractNFTGenesisUTXO),
		mk(storage.StoreTypeContractNFTOwnersIncomeValid),
		mk(storage.StoreTypeContractNFTOwnersIncome),
		mk(storage.StoreTypeContractNFTOwnersSpend),
		mk(storage.StoreTypeContractNFTAddressHistory),
		mk(storage.StoreTypeContractNFTGenesisHistory),
		mk(storage.StoreTypeAddressNFTIncomeValid),
		mk(storage.StoreTypeCodeHashGenesisNFTIncomeValid),
		mk(storage.StoreTypeUnCheckNftIncome),
		mk(storage.StoreTypeUsedNFTIncome),
		mk(storage.StoreTypeInvalidNftOutpoint),
		nil)
	return idx, func() {}
}

func sellFtOutput(txID string, idx int64, height int64) *ContractNftOutput {
	return &ContractNftOutput{
		Address:         "1SellerAddr",
		Value:           "1000",
		Index:           idx,
		Height:          height,
		ContractType:    "nft_sell_ft",
		CodeHash:        "aabbcc",
		Genesis:         "ddeeff",
		TokenIndex:      42,
		ContractAddress: "1ContractAddr",
		NftAddress:      "1SellerAddr",
		Price:           25000000,
		FtCodeHash:      "c9cc7bbd",
		FtTokenID:       "2ee1af1a",
	}
}

func spaceSellOutput(txID string, idx int64, height int64) *ContractNftOutput {
	return &ContractNftOutput{
		Address:         "1SellerAddr",
		Value:           "600",
		Index:           idx,
		Height:          height,
		ContractType:    "nft_sell",
		CodeHash:        "aabbcc",
		Genesis:         "ddeeff",
		TokenIndex:      7,
		ContractAddress: "1SpaceContract",
		NftAddress:      "1SellerAddr",
		Price:           300000000,
	}
}

func TestSellFtIncomeAndSpendIndexing(t *testing.T) {
	dir := t.TempDir()
	idx, _ := newTestStores(t, dir)

	// Block 100: one ft listing + one space listing created
	block1 := &ContractNftBlock{
		Height:    100,
		Timestamp: 1700000000,
		Transactions: []*ContractNftTransaction{
			{
				ID:       "ftlisttx",
				Outputs:  []*ContractNftOutput{sellFtOutput("ftlisttx", 0, 100)},
				Inputs:   []*ContractNftInput{},
				Timestamp: 1700000000,
			},
			{
				ID:       "spacelisttx",
				Outputs:  []*ContractNftOutput{spaceSellOutput("spacelisttx", 0, 100)},
				Inputs:   []*ContractNftInput{},
				Timestamp: 1700000000,
			},
		},
	}
	if err := idx.IndexBlock(block1, false); err != nil {
		t.Fatalf("index block1: %v", err)
	}

	// ft income row must be in the ft store, not the space store
	data, _, err := idx.addressSellFtNftIncomeStore.GetWithShard([]byte("1SellerAddr"))
	if err != nil {
		t.Fatalf("ft income missing: %v", err)
	}
	if !strings.Contains(string(data), "25000000") || !strings.Contains(string(data), "c9cc7bbd") || !strings.Contains(string(data), "2ee1af1a") {
		t.Fatalf("ft income row wrong: %s", string(data))
	}

	spaceData, _, err := idx.addressSellNftIncomeStore.GetWithShard([]byte("1SellerAddr"))
	if err != nil {
		t.Fatalf("space income missing: %v", err)
	}
	if strings.Contains(string(spaceData), "c9cc7bbd") {
		t.Fatal("space sell store must not contain ft rows")
	}
	if !strings.Contains(string(spaceData), "300000000") {
		t.Fatalf("space income row wrong: %s", string(spaceData))
	}

	// market listings (mempool nil): expect both kinds merged
	listings, total, _, err := idx.GetNftMarketListingsByAddress("1SellerAddr", "", "", 0, 100)
	if err != nil {
		t.Fatalf("market query: %v", err)
	}
	if total != 2 || len(listings) != 2 {
		t.Fatalf("expected 2 listings, got total=%d len=%d", total, len(listings))
	}
	kinds := map[string]bool{}
	for _, l := range listings {
		kinds[l.Kind] = true
		if l.Kind == "ft" {
			if l.Price != 25000000 || l.FtCodeHash != "c9cc7bbd" || l.FtTokenID != "2ee1af1a" {
				t.Fatalf("ft listing wrong: %+v", l)
			}
			if l.TokenIndex != 42 {
				t.Fatalf("ft tokenIndex wrong: %d", l.TokenIndex)
			}
		}
		if l.Kind == "space" && (l.FtCodeHash != "" || l.FtTokenID != "") {
			t.Fatal("space listing must have empty ft fields")
		}
	}
	if !kinds["space"] || !kinds["ft"] {
		t.Fatalf("expected both kinds, got %v", kinds)
	}

	// genesis market query must also merge
	glistings, gtotal, _, err := idx.GetNftMarketListingsByGenesis("aabbcc", "ddeeff", 0, 100)
	if err != nil {
		t.Fatalf("genesis market query: %v", err)
	}
	if gtotal != 2 || len(glistings) != 2 {
		t.Fatalf("expected 2 genesis listings, got total=%d len=%d", gtotal, len(glistings))
	}

	// regression: the old space-only query must exclude ft rows
	sells, stotal, _, err := idx.GetNftSellUTXOsByAddress("1SellerAddr", "", "", 0, 100)
	if err != nil {
		t.Fatalf("space sell query: %v", err)
	}
	if stotal != 1 || len(sells) != 1 {
		t.Fatalf("space sell query must return exactly 1 (space) row, got total=%d len=%d", stotal, len(sells))
	}
	if sells[0].TokenIndex != 7 {
		t.Fatalf("space sell row wrong tokenIndex: %d", sells[0].TokenIndex)
	}

	// Block 101: ft listing is spent
	block2 := &ContractNftBlock{
		Height:    101,
		Timestamp: 1700000100,
		Transactions: []*ContractNftTransaction{
			{
				ID:        "buytx",
				Inputs:    []*ContractNftInput{{TxPoint: "ftlisttx:0"}},
				Outputs:   []*ContractNftOutput{},
				Timestamp: 1700000100,
			},
		},
	}
	if err := idx.IndexBlock(block2, false); err != nil {
		t.Fatalf("index block2: %v", err)
	}

	// ft spend row must exist in ft spend store
	spendData, _, err := idx.addressSellFtNftSpendStore.GetWithShard([]byte("1SellerAddr"))
	if err != nil {
		t.Fatalf("ft spend missing: %v", err)
	}
	if !strings.Contains(string(spendData), "ftlisttx") {
		t.Fatalf("ft spend row wrong: %s", string(spendData))
	}

	// market query must now exclude the spent ft listing
	listings2, total2, _, err := idx.GetNftMarketListingsByAddress("1SellerAddr", "", "", 0, 100)
	if err != nil {
		t.Fatalf("market query after spend: %v", err)
	}
	if total2 != 1 || len(listings2) != 1 || listings2[0].Kind != "space" {
		t.Fatalf("after spend expected only space listing, got total=%d listings=%+v", total2, listings2)
	}

	// and the space sell regression query is unaffected
	sells2, stotal2, _, err := idx.GetNftSellUTXOsByAddress("1SellerAddr", "", "", 0, 100)
	if err != nil {
		t.Fatalf("space sell query after spend: %v", err)
	}
	if stotal2 != 1 {
		t.Fatalf("space sell regression after spend: total=%d", stotal2)
	}
	_ = sells2
}
