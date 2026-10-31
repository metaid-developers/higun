package indexer

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/metaid/utxo_indexer/syslogs"
)

var IsHandleReorg bool

func (idx *UTXOIndexer) DeleteDataByBlockHeight(blockHeight int64) error {
	// Implement the logic to delete data by block height
	//先看看有没有独立文件
	block, err := LoadFBlockPart(blockHeight, "", -1)
	if err == nil {
		// 找到独立文件，进行删除
		if err := idx.DoDelete(block); err != nil {
			return fmt.Errorf("failed to delete block %d: %w", blockHeight, err)
		}
	}
	//再看看有没有分片文件
	for i := 0; i < 10000; i++ {
		block, err := LoadFBlockPart(blockHeight, "utxo", i)
		if err == errors.New("noFile") {
			break
		}
		if err == nil {
			if err := idx.DoDelete(block); err != nil {
				return fmt.Errorf("failed to delete block %d: %w", blockHeight, err)
			}
		}
	}
	for i := 0; i < 10000; i++ {
		block, err := LoadFBlockPart(blockHeight, "spend", i)
		if err == errors.New("noFile") {
			break
		}
		if err == nil {
			if err := idx.DoDelete(block); err != nil {
				return fmt.Errorf("failed to delete block %d: %w", blockHeight, err)
			}
		}
	}
	return nil
}
func (idx *UTXOIndexer) DoDelete(block *Block) error {
	var balanceDeltas map[string]confirmedBalanceDelta
	if idx.balanceStore != nil {
		balanceDeltas = make(map[string]confirmedBalanceDelta)
		for address, incomes := range block.IncomeData {
			for _, income := range incomes {
				parts := strings.Split(income, "@")
				if len(parts) < 3 {
					continue
				}
				amount, err := strconv.ParseInt(parts[2], 10, 64)
				if err != nil {
					continue
				}
				addConfirmedBalanceDelta(balanceDeltas, address, -amount, -1)
			}
		}

		seenOutpoints := make(map[string]struct{})
		spendOutpoints := make([]string, 0)
		for _, spends := range block.SpendData {
			for _, spend := range spends {
				parts := strings.Split(spend, "@")
				if len(parts) < 1 || parts[0] == "" {
					continue
				}
				outpoint := parts[0]
				if _, exists := seenOutpoints[outpoint]; exists {
					continue
				}
				seenOutpoints[outpoint] = struct{}{}
				spendOutpoints = append(spendOutpoints, outpoint)
			}
		}
		if len(spendOutpoints) > 0 {
			spentDetails, err := idx.utxoStore.QueryUTXODetails(&spendOutpoints)
			if err != nil {
				return fmt.Errorf("query spent outpoint details for rollback: %w", err)
			}
			for _, detail := range spentDetails {
				addConfirmedBalanceDelta(balanceDeltas, detail.Address, detail.Amount, 1)
			}
		}
	}

	//fmt.Println("--------UTXO Data-------")
	const batchSize = 10000
	utxos := make([]string, 0, batchSize)
	for k := range block.UtxoData {
		utxos = append(utxos, k)
		if len(utxos) >= batchSize {
			if err := idx.utxoStore.BatchDelete(utxos); err != nil {
				return fmt.Errorf("batch delete failed: %w", err)
			}
			utxos = utxos[:0]
		}
	}
	// 删除剩余未满 batch 的
	if len(utxos) > 0 {
		if err := idx.utxoStore.BatchDelete(utxos); err != nil {
			return fmt.Errorf("batch delete failed: %w", err)
		}
	}
	// Inscription carrier records exist only for outputs created by this
	// block; drop them so a replacement block re-derives them. Records of
	// outpoints this block merely spent must survive: after rollback those
	// UTXOs are live again.
	if idx.carrierStore != nil && len(block.UtxoData) > 0 {
		carrierKeys := make([]string, 0, batchSize)
		for txid, rows := range block.UtxoData {
			for _, row := range rows {
				parts := strings.Split(row, "@")
				if len(parts) < 4 {
					continue
				}
				if vout, err := strconv.Atoi(parts[3]); err == nil {
					carrierKeys = append(carrierKeys, txid+":"+strconv.Itoa(vout))
				}
			}
			if len(carrierKeys) >= batchSize {
				if err := idx.carrierStore.BatchDelete(carrierKeys); err != nil {
					return fmt.Errorf("carrier batch delete failed: %w", err)
				}
				carrierKeys = carrierKeys[:0]
			}
		}
		if len(carrierKeys) > 0 {
			if err := idx.carrierStore.BatchDelete(carrierKeys); err != nil {
				return fmt.Errorf("carrier batch delete failed: %w", err)
			}
		}
	}
	//fmt.Println("--------Income Data-------")
	incomes := make(map[string][]string, batchSize)
	for k, v := range block.IncomeData {
		incomes[k] = v
		if len(incomes) >= batchSize {
			if err := idx.addressStore.BatchDeleteByMap(incomes); err != nil {
				return fmt.Errorf("batch delete failed: %w", err)
			}
			incomes = make(map[string][]string, batchSize)
		}
	}
	// 删除剩余未满 batch 的
	if len(incomes) > 0 {
		if err := idx.addressStore.BatchDeleteByMap(incomes); err != nil {
			return fmt.Errorf("batch delete failed: %w", err)
		}
	}
	//fmt.Println("--------Spend Data-------")
	spends := make(map[string][]string, batchSize)
	for k, v := range block.SpendData {
		spends[k] = v
		if len(spends) >= batchSize {
			if err := idx.spendStore.BatchDeleteByMap(spends); err != nil {
				return fmt.Errorf("batch delete failed: %w", err)
			}
			spends = make(map[string][]string, batchSize)
		}
	}
	// 删除剩余未满 batch 的
	if len(spends) > 0 {
		if err := idx.spendStore.BatchDeleteByMap(spends); err != nil {
			return fmt.Errorf("batch delete failed: %w", err)
		}
	}

	if err := idx.updateConfirmedBalanceIndexes(balanceDeltas, false); err != nil {
		return fmt.Errorf("rollback balance indexes failed: %w", err)
	}
	return nil
}
func (idx *UTXOIndexer) HandleReorg(fromHeight, toHeight int64, bcClient interface{}) error {
	IsHandleReorg = true
	for i := fromHeight; i <= toHeight; i++ {
		if err := idx.DeleteDataByBlockHeight(i); err != nil {
			return fmt.Errorf("failed to delete data for block %d: %w", i, err)
		}
	}
	heightStr := strconv.FormatInt(fromHeight-1, 10)
	err := idx.metaStore.Set([]byte("last_indexed_height"), []byte(heightStr))
	if err != nil {
		errMsg := syslogs.ErrLog{
			ErrType:      "ReorgResetLocal",
			Timestamp:    time.Now().Unix(),
			ErrorMessage: err.Error(),
		}
		syslogs.InsertErrLog(errMsg)
	}
	if err := syslogs.UpdateReorgStatus(fromHeight, 1); err != nil {
		return fmt.Errorf("failed to update reorg status: %w", err)
	}
	if err := syslogs.UpdateIndexerReorg(int(fromHeight), int(toHeight)); err != nil {
		return fmt.Errorf("failed to update indexer reorg: %w", err)
	}
	//重建内存池
	if idx.mempoolManager != nil {
		err = idx.mempoolManager.RestartMempool(bcClient)
		if err != nil {
			return fmt.Errorf("failed to rebuild mempool: %w", err)
		}
	}

	IsHandleReorg = false
	return nil
}
