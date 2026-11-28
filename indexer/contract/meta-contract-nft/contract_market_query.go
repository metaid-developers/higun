package indexer

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/storage"
)

// NftMarketListing is a merged market view of one NFT sell listing (SPACE or FT priced).
type NftMarketListing struct {
	Kind            string `json:"kind"` // "space" | "ft"
	CodeHash        string `json:"codeHash"`
	Genesis         string `json:"genesis"`
	TokenIndex      uint64 `json:"tokenIndex"`
	SellerAddress   string `json:"sellerAddress"`
	ContractAddress string `json:"contractAddress"`
	Txid            string `json:"txid"`
	TxIndex         int64  `json:"txIndex"`
	Value           int64  `json:"value"`
	ValueString     string `json:"valueString"`
	Height          int64  `json:"height"` // -1 = mempool
	Price           uint64 `json:"price"`  // sats for space / FT raw units for ft
	FtCodeHash      string `json:"ftCodeHash"`
	FtTokenID       string `json:"ftTokenID"`
	IsReady         bool   `json:"isReady"`
	SensibleId      string `json:"sensibleId"`
	TokenSupply     uint64 `json:"tokenSupply"`
	MetaTxId        string `json:"metaTxId"`
	MetaOutputIndex uint64 `json:"metaOutputIndex"`
	Flag            string `json:"flag"`
}

// annotate fills nft info and isReady for a market listing.
func (i *ContractNftIndexer) annotateMarketListing(l *NftMarketListing) {
	nftInfo, err := i.GetNftInfo(l.CodeHash, l.Genesis, fmt.Sprintf("%d", l.TokenIndex))
	if err == nil && nftInfo != nil {
		l.SensibleId = nftInfo.SensibleId
		l.TokenSupply = nftInfo.TokenSupply
		l.MetaTxId = nftInfo.MetaTxId
		l.MetaOutputIndex = nftInfo.MetaOutputIndex
	}
	nftUtxo, err := i.GetFastNftUTXOsByCodeHashGenesis(l.CodeHash, l.Genesis, l.TokenIndex)
	if err == nil && nftUtxo != nil {
		l.IsReady = nftUtxo.Address == l.ContractAddress
	} else {
		l.IsReady = false
	}
}

// collectAddressSellListings reads one kind of address-keyed sell stores (confirmed + mempool) into acc.
func (i *ContractNftIndexer) collectAddressSellListings(
	incomeStore, spendStore *storage.PebbleStore,
	kind, address, codeHash, genesis string,
	acc map[string]*NftMarketListing,
) error {
	addrKey := []byte(address)
	spendMap := make(map[string]struct{})

	spendData, _, err := spendStore.GetWithShard(addrKey)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("load spend history: %w", err)
	}
	if err == nil {
		for _, spendValue := range strings.Split(string(spendData), ",") {
			if spendValue == "" {
				continue
			}
			// spendValue: txid@index@codeHash@genesis@tokenIndex@value@height@usedTxId,...
			spendValueStrs := strings.Split(spendValue, "@")
			if len(spendValueStrs) >= 2 {
				spendMap[spendValueStrs[0]+":"+spendValueStrs[1]] = struct{}{}
			}
		}
	}

	var mempoolIncomeList, mempoolSpendList []common.NftUtxo
	if i.mempoolMgr != nil {
		if kind == "ft" {
			mempoolIncomeList, mempoolSpendList, err = i.mempoolMgr.GetSellFtNftUTXOsByAddress(address, codeHash, genesis)
		} else {
			mempoolIncomeList, mempoolSpendList, err = i.mempoolMgr.GetSellNftUTXOsByAddress(address, codeHash, genesis)
		}
		if err != nil {
			return fmt.Errorf("failed to get mempool UTXOs: %w", err)
		}
	}
	for _, utxo := range mempoolSpendList {
		spendMap[utxo.TxID+":"+utxo.Index] = struct{}{}
	}

	data, _, err := incomeStore.GetWithShard(addrKey)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}

	for _, part := range strings.Split(string(data), ",") {
		if part == "" {
			continue
		}
		// codeHash@genesis@TokenIndex@Price@ContractAddress@TxID@Index@Value@height[@ftCodeHash@ftTokenID]
		incomes := strings.Split(part, "@")
		if len(incomes) < 9 {
			continue
		}
		if codeHash != "" && codeHash != incomes[0] {
			continue
		}
		if genesis != "" && genesis != incomes[1] {
			continue
		}
		key := incomes[5] + ":" + incomes[6]
		if _, exists := spendMap[key]; exists {
			continue
		}
		if _, exists := acc[key]; exists {
			continue
		}
		tokenIndex, _ := strconv.ParseUint(incomes[2], 10, 64)
		price, _ := strconv.ParseUint(incomes[3], 10, 64)
		value, _ := strconv.ParseInt(incomes[7], 10, 64)
		height, _ := strconv.ParseInt(incomes[8], 10, 64)
		txIndex, _ := strconv.ParseInt(incomes[6], 10, 64)
		l := &NftMarketListing{
			Kind:            kind,
			CodeHash:        incomes[0],
			Genesis:         incomes[1],
			TokenIndex:      tokenIndex,
			SellerAddress:   address,
			ContractAddress: incomes[4],
			Txid:            incomes[5],
			TxIndex:         txIndex,
			Value:           value,
			ValueString:     incomes[7],
			Height:          height,
			Price:           price,
			Flag:            fmt.Sprintf("%s_%s", incomes[5], incomes[6]),
		}
		if len(incomes) >= 11 {
			l.FtCodeHash = incomes[9]
			l.FtTokenID = incomes[10]
		}
		acc[key] = l
	}

	for _, utxo := range mempoolIncomeList {
		if codeHash != "" && codeHash != utxo.CodeHash {
			continue
		}
		if genesis != "" && genesis != utxo.Genesis {
			continue
		}
		key := utxo.TxID + ":" + utxo.Index
		if _, exists := spendMap[key]; exists {
			continue
		}
		if _, exists := acc[key]; exists {
			continue
		}
		tokenIndex, _ := strconv.ParseUint(utxo.TokenIndex, 10, 64)
		price, _ := strconv.ParseUint(utxo.Price, 10, 64)
		value, _ := strconv.ParseInt(utxo.Value, 10, 64)
		txIndex, _ := strconv.ParseInt(utxo.Index, 10, 64)
		acc[key] = &NftMarketListing{
			Kind:            kind,
			CodeHash:        utxo.CodeHash,
			Genesis:         utxo.Genesis,
			TokenIndex:      tokenIndex,
			SellerAddress:   utxo.Address,
			ContractAddress: utxo.ContractAddress,
			Txid:            utxo.TxID,
			TxIndex:         txIndex,
			Value:           value,
			ValueString:     utxo.Value,
			Height:          -1,
			Price:           price,
			FtCodeHash:      utxo.FtCodeHash,
			FtTokenID:       utxo.FtTokenID,
			Flag:            fmt.Sprintf("%s_%s", utxo.TxID, utxo.Index),
		}
	}
	return nil
}

// GetNftMarketListingsByAddress merges space + ft sell listings for an address, sorted by tokenIndex.
func (i *ContractNftIndexer) GetNftMarketListingsByAddress(address, codeHash, genesis string, cursor, size int) (listings []*NftMarketListing, total int, nextCursor int, err error) {
	if address == "" {
		return nil, 0, 0, fmt.Errorf("address parameter is required")
	}
	if size <= 0 {
		size = 100
	}
	if size > 500 {
		size = 500
	}
	if cursor < 0 {
		cursor = 0
	}

	acc := make(map[string]*NftMarketListing)
	if err := i.collectAddressSellListings(i.addressSellNftIncomeStore, i.addressSellNftSpendStore, "space", address, codeHash, genesis, acc); err != nil {
		return nil, 0, 0, err
	}
	if err := i.collectAddressSellListings(i.addressSellFtNftIncomeStore, i.addressSellFtNftSpendStore, "ft", address, codeHash, genesis, acc); err != nil {
		return nil, 0, 0, err
	}

	for _, l := range acc {
		i.annotateMarketListing(l)
		listings = append(listings, l)
	}
	sort.Slice(listings, func(a, b int) bool {
		return listings[a].TokenIndex < listings[b].TokenIndex
	})

	total = len(listings)
	startIndex := cursor
	if startIndex > total {
		startIndex = total
	}
	endIndex := startIndex + size
	if endIndex > total {
		endIndex = total
	}
	if startIndex < total {
		listings = listings[startIndex:endIndex]
	} else {
		listings = []*NftMarketListing{}
	}
	nextCursor = 0
	if endIndex < total {
		nextCursor = endIndex
	}
	return listings, total, nextCursor, nil
}

// collectGenesisSellListings reads one kind of codeHash@genesis-keyed sell stores (confirmed + mempool) into acc.
func (i *ContractNftIndexer) collectGenesisSellListings(
	incomeStore, spendStore *storage.PebbleStore,
	kind, codeHash, genesis string,
	acc map[string]*NftMarketListing,
) error {
	key := common.ConcatBytesOptimized([]string{codeHash, genesis}, "@")
	keyBytes := []byte(key)
	spendMap := make(map[string]struct{})

	spendData, _, err := spendStore.GetWithShard(keyBytes)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("load spend history: %w", err)
	}
	if err == nil {
		for _, spendValue := range strings.Split(string(spendData), ",") {
			if spendValue == "" {
				continue
			}
			// spendValue: txid@index@NftAddress@tokenIndex@value@height@usedTxId,...
			spendValueStrs := strings.Split(spendValue, "@")
			if len(spendValueStrs) >= 2 {
				spendMap[spendValueStrs[0]+":"+spendValueStrs[1]] = struct{}{}
			}
		}
	}

	var mempoolIncomeList, mempoolSpendList []common.NftUtxo
	if i.mempoolMgr != nil {
		if kind == "ft" {
			mempoolIncomeList, mempoolSpendList, err = i.mempoolMgr.GetSellFtNftUTXOsByCodeHashGenesis(codeHash, genesis)
		} else {
			mempoolIncomeList, mempoolSpendList, err = i.mempoolMgr.GetSellNftUTXOsByCodeHashGenesis(codeHash, genesis)
		}
		if err != nil {
			return fmt.Errorf("failed to get mempool UTXOs: %w", err)
		}
	}
	for _, utxo := range mempoolSpendList {
		spendMap[utxo.TxID+":"+utxo.Index] = struct{}{}
	}

	data, _, err := incomeStore.GetWithShard(keyBytes)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}

	for _, part := range strings.Split(string(data), ",") {
		if part == "" {
			continue
		}
		// NftAddress@TokenIndex@Price@ContractAddress@TxID@Index@Value@height[@ftCodeHash@ftTokenID]
		incomes := strings.Split(part, "@")
		if len(incomes) < 8 {
			continue
		}
		utxoKey := incomes[4] + ":" + incomes[5]
		if _, exists := spendMap[utxoKey]; exists {
			continue
		}
		if _, exists := acc[utxoKey]; exists {
			continue
		}
		tokenIndex, _ := strconv.ParseUint(incomes[1], 10, 64)
		price, _ := strconv.ParseUint(incomes[2], 10, 64)
		value, _ := strconv.ParseInt(incomes[6], 10, 64)
		height, _ := strconv.ParseInt(incomes[7], 10, 64)
		txIndex, _ := strconv.ParseInt(incomes[5], 10, 64)
		l := &NftMarketListing{
			Kind:            kind,
			CodeHash:        codeHash,
			Genesis:         genesis,
			TokenIndex:      tokenIndex,
			SellerAddress:   incomes[0],
			ContractAddress: incomes[3],
			Txid:            incomes[4],
			TxIndex:         txIndex,
			Value:           value,
			ValueString:     incomes[6],
			Height:          height,
			Price:           price,
			Flag:            fmt.Sprintf("%s_%s", incomes[4], incomes[5]),
		}
		if len(incomes) >= 10 {
			l.FtCodeHash = incomes[8]
			l.FtTokenID = incomes[9]
		}
		acc[utxoKey] = l
	}

	for _, utxo := range mempoolIncomeList {
		utxoKey := utxo.TxID + ":" + utxo.Index
		if _, exists := spendMap[utxoKey]; exists {
			continue
		}
		if _, exists := acc[utxoKey]; exists {
			continue
		}
		tokenIndex, _ := strconv.ParseUint(utxo.TokenIndex, 10, 64)
		price, _ := strconv.ParseUint(utxo.Price, 10, 64)
		value, _ := strconv.ParseInt(utxo.Value, 10, 64)
		txIndex, _ := strconv.ParseInt(utxo.Index, 10, 64)
		acc[utxoKey] = &NftMarketListing{
			Kind:            kind,
			CodeHash:        codeHash,
			Genesis:         genesis,
			TokenIndex:      tokenIndex,
			SellerAddress:   utxo.Address,
			ContractAddress: utxo.ContractAddress,
			Txid:            utxo.TxID,
			TxIndex:         txIndex,
			Value:           value,
			ValueString:     utxo.Value,
			Height:          -1,
			Price:           price,
			FtCodeHash:      utxo.FtCodeHash,
			FtTokenID:       utxo.FtTokenID,
			Flag:            fmt.Sprintf("%s_%s", utxo.TxID, utxo.Index),
		}
	}
	return nil
}

// GetNftMarketListingsByGenesis merges space + ft sell listings for an album, sorted by tokenIndex.
func (i *ContractNftIndexer) GetNftMarketListingsByGenesis(codeHash, genesis string, cursor, size int) (listings []*NftMarketListing, total int, nextCursor int, err error) {
	if codeHash == "" || genesis == "" {
		return nil, 0, 0, fmt.Errorf("codeHash and genesis parameters are required")
	}
	if size <= 0 {
		size = 100
	}
	if size > 500 {
		size = 500
	}
	if cursor < 0 {
		cursor = 0
	}

	acc := make(map[string]*NftMarketListing)
	if err := i.collectGenesisSellListings(i.codeHashGenesisSellNftIncomeStore, i.codeHashGenesisSellNftSpendStore, "space", codeHash, genesis, acc); err != nil {
		return nil, 0, 0, err
	}
	if err := i.collectGenesisSellListings(i.codeHashGenesisSellFtNftIncomeStore, i.codeHashGenesisSellFtNftSpendStore, "ft", codeHash, genesis, acc); err != nil {
		return nil, 0, 0, err
	}

	for _, l := range acc {
		i.annotateMarketListing(l)
		listings = append(listings, l)
	}
	sort.Slice(listings, func(a, b int) bool {
		return listings[a].TokenIndex < listings[b].TokenIndex
	})

	total = len(listings)
	startIndex := cursor
	if startIndex > total {
		startIndex = total
	}
	endIndex := startIndex + size
	if endIndex > total {
		endIndex = total
	}
	if startIndex < total {
		listings = listings[startIndex:endIndex]
	} else {
		listings = []*NftMarketListing{}
	}
	nextCursor = 0
	if endIndex < total {
		nextCursor = endIndex
	}
	return listings, total, nextCursor, nil
}
