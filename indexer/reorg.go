package indexer

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/syslogs"
)

var IsHandleReorg bool

// DeleteDataByBlockHeight rolls back all traces of one block. Rollback data is
// rebuilt from the chain first (the RPC path is always available and its
// spend attribution is resolved against the still-present parent rows), and
// the blockfile archive is only a fallback — archive writes are async and
// disabled by default, so a silent no-op there used to leave the rolled-back
// block's income rows behind and mint phantom confirmed balances.
func (idx *UTXOIndexer) DeleteDataByBlockHeight(blockHeight int64) error {
	block, chainErr := idx.buildRollbackBlockFromChain(blockHeight)
	if chainErr != nil {
		archived, archiveErr := loadRollbackBlockFromFiles(blockHeight)
		if archiveErr != nil {
			return fmt.Errorf("no rollback data for block %d (chain: %v, archive: %v)", blockHeight, chainErr, archiveErr)
		}
		block = archived
	}
	if block == nil {
		return fmt.Errorf("no rollback data for block %d", blockHeight)
	}
	if err := idx.DoDelete(block); err != nil {
		return fmt.Errorf("failed to delete block %d: %w", blockHeight, err)
	}
	return nil
}

// buildRollbackBlockFromChain reconstructs the rollback block (UtxoData,
// IncomeData, SpendData in the exact formats indexIncome/processSpend wrote)
// from the block's transactions via the RPC client. Spend attribution
// resolves each input outpoint against the utxoStore rows — parents inside
// the rollback range must still be present, which HandleReorg guarantees by
// rolling back newest-first — falling back to the node resolver for drifted
// rows (and recording the canonical outpoint form, matching the fix that
// keeps confirmed spend records under the public txid).
func (idx *UTXOIndexer) buildRollbackBlockFromChain(blockHeight int64) (*Block, error) {
	if idx == nil || idx.blockchainClient == nil {
		return nil, fmt.Errorf("blockchain client not configured")
	}
	block, err := idx.blockchainClient.GetBlock(blockHeight)
	if err != nil {
		return nil, fmt.Errorf("fetch block %d: %w", blockHeight, err)
	}
	if block == nil {
		return nil, fmt.Errorf("fetch block %d: nil block", blockHeight)
	}
	blockTimeStr := strconv.FormatInt(block.BlockTime, 10)

	rb := &Block{
		Height:     int(blockHeight),
		BlockHash:  block.BlockHash,
		BlockTime:  block.BlockTime,
		UtxoData:   make(map[string][]string),
		IncomeData: make(map[string][]string),
		SpendData:  make(map[string][]string),
	}

	type inputRef struct {
		point   string
		spender string
	}
	var inputs []inputRef
	var swapInputs []inputRef
	var obInputs []inputRef
	for _, tx := range block.Transactions {
		if tx == nil {
			continue
		}
		for x, out := range tx.Outputs {
			if out == nil {
				continue
			}
			address := out.Address
			if address == "" {
				address = "errAddress"
			}
			// Same row formats as indexIncome so DoDelete's segment deletes
			// and carrier cleanup match what was written at index time.
			rb.UtxoData[tx.ID] = append(rb.UtxoData[tx.ID], common.ConcatBytesOptimized([]string{address, out.Amount, blockTimeStr, strconv.Itoa(x)}, "@"))
			// Orderbook contract outputs have custom locking scripts (often errAddress),
			// so capture rollback rows before the errAddress skip.
			if out.ScriptHex != "" && idx.orderbookStore != nil {
				if codeHash := MatchOrderbookScriptHex(out.ScriptHex); codeHash != "" {
					point := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x)}, ":")
					if rb.OrderbookIncomeData == nil {
						rb.OrderbookIncomeData = make(map[string][]string)
					}
					rb.OrderbookIncomeData[obIncomeKeyPrefix+codeHash] = append(rb.OrderbookIncomeData[obIncomeKeyPrefix+codeHash],
						common.ConcatBytesOptimized([]string{point, out.Amount, strconv.FormatInt(blockHeight, 10), out.ScriptHex}, "@"))
					rb.OrderbookPointKeys = append(rb.OrderbookPointKeys, point)
				}
			}
			if address == "errAddress" {
				continue
			}
			rb.IncomeData[address] = append(rb.IncomeData[address], common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x), out.Amount, blockTimeStr}, "@"))
			// Swap whitelist rows this block created must roll back with it.
			if out.ScriptHex != "" && idx.swapStore != nil {
				if scriptHash := swapScriptHashOf(out.ScriptHex); scriptHash != "" {
					point := common.ConcatBytesOptimized([]string{tx.ID, strconv.Itoa(x)}, ":")
					if rb.SwapIncomeData == nil {
						rb.SwapIncomeData = make(map[string][]string)
					}
					rb.SwapIncomeData[swapIncomeKeyPrefix+scriptHash] = append(rb.SwapIncomeData[swapIncomeKeyPrefix+scriptHash],
						common.ConcatBytesOptimized([]string{point, out.Amount, strconv.FormatInt(blockHeight, 10), out.ScriptHex}, "@"))
					rb.SwapPointKeys = append(rb.SwapPointKeys, point)
				}
			}
		}
		for _, in := range tx.Inputs {
			if in == nil || strings.HasPrefix(in.TxPoint, zeroTxid+":") {
				continue // coinbase: nothing to un-spend
			}
			inputs = append(inputs, inputRef{point: in.TxPoint, spender: tx.ID})
			if idx.swapStore != nil {
				swapInputs = append(swapInputs, inputRef{point: in.TxPoint, spender: tx.ID})
			}
			if idx.orderbookStore != nil {
				obInputs = append(obInputs, inputRef{point: in.TxPoint, spender: tx.ID})
			}
		}
	}
	if len(inputs) == 0 && len(swapInputs) == 0 && len(obInputs) == 0 {
		return rb, nil
	}

	// Attribute every spend to its owner address. DB first (parent rows are
	// present thanks to newest-first rollback), node fallback for the rest.
	pointTxMap := make(map[string]string, len(inputs))
	allPoints := make([]string, 0, len(inputs))
	for _, in := range inputs {
		pointTxMap[in.point] = in.spender
		allPoints = append(allPoints, in.point)
	}
	addressResult := make(map[string][]string, len(inputs)/2)
	unresolved, err := idx.utxoStore.QueryUTXODetails(&allPoints)
	if err != nil {
		return nil, fmt.Errorf("resolve spend owners for block %d: %w", blockHeight, err)
	}
	resolvedPoints := make(map[string]struct{}, len(unresolved))
	for outpoint, detail := range unresolved {
		addressResult[detail.Address] = append(addressResult[detail.Address], outpoint)
		resolvedPoints[outpoint] = struct{}{}
	}
	var unresolvedPoints []string
	for _, point := range allPoints {
		if _, ok := resolvedPoints[point]; !ok {
			unresolvedPoints = append(unresolvedPoints, point)
		}
	}
	var rewrites map[string]string
	if len(unresolvedPoints) > 0 && idx.spendNodeResolver != nil {
		// Deltas are discarded: DoDelete derives rollback deltas itself from
		// the rebuilt IncomeData/SpendData below.
		throwaway := make(map[string]confirmedBalanceDelta)
		_, rewrites = idx.resolveUnresolvedSpendInputs(unresolvedPoints, addressResult, throwaway, blockHeight)
	}
	for address, points := range addressResult {
		for _, point := range points {
			outpoint := point
			if canonical, ok := rewrites[point]; ok {
				outpoint = canonical
			}
			rb.SpendData[address] = append(rb.SpendData[address], common.ConcatBytesOptimized([]string{outpoint, blockTimeStr, pointTxMap[point]}, "@"))
		}
	}

	// Swap spend rows: every input whose prevout has a swap p: row gets its
	// spend ledger row rolled back too. The p: rows of same-block parents
	// are still present here (DoDelete runs after this builder).
	if idx.swapStore != nil && len(swapInputs) > 0 {
		points := make([]string, 0, len(swapInputs))
		for _, in := range swapInputs {
			points = append(points, in.point)
		}
		swapPoints, swapErr := idx.resolveSwapPointsBatch(points, 4)
		if swapErr != nil {
			log.Printf("[SwapRollback] resolve swap spend points for block %d failed: %v (swap spend rows left in place)", blockHeight, swapErr)
		} else if len(swapPoints) > 0 {
			heightStr := strconv.FormatInt(blockHeight, 10)
			rb.SwapSpendData = make(map[string][]string, len(swapPoints))
			for point, scriptHash := range swapPoints {
				key := swapSpendKeyPrefix + scriptHash
				rb.SwapSpendData[key] = append(rb.SwapSpendData[key],
					common.ConcatBytesOptimized([]string{point, pointTxMap[point], heightStr}, "@"))
			}
		}
	}
	// Orderbook spend rows: every input whose prevout has an orderbook p: row
	// gets its spend ledger row rolled back too.
	if idx.orderbookStore != nil && len(obInputs) > 0 {
		points := make([]string, 0, len(obInputs))
		for _, in := range obInputs {
			points = append(points, in.point)
		}
		obPoints, obErr := idx.resolveOrderbookPointsBatch(points, 4)
		if obErr != nil {
			log.Printf("[OrderbookRollback] resolve orderbook spend points for block %d failed: %v", blockHeight, obErr)
		} else if len(obPoints) > 0 {
			heightStr := strconv.FormatInt(blockHeight, 10)
			rb.OrderbookSpendData = make(map[string][]string, len(obPoints))
			for point, codeHash := range obPoints {
				key := obSpendKeyPrefix + codeHash
				rb.OrderbookSpendData[key] = append(rb.OrderbookSpendData[key],
					common.ConcatBytesOptimized([]string{point, pointTxMap[point], heightStr}, "@"))
			}
		}
	}
	return rb, nil
}

// loadRollbackBlockFromFiles assembles the rollback block from the blockfile
// archive (independent file plus utxo/spend shard parts), merged into one
// Block so a single DoDelete dedups outpoints across parts.
func loadRollbackBlockFromFiles(blockHeight int64) (*Block, error) {
	merged := &Block{
		Height:     int(blockHeight),
		UtxoData:   make(map[string][]string),
		IncomeData: make(map[string][]string),
		SpendData:  make(map[string][]string),
	}
	found := false
	appendPart := func(part *Block) {
		found = true
		if part == nil {
			return
		}
		if part.BlockHash != "" && merged.BlockHash == "" {
			merged.BlockHash = part.BlockHash
			merged.BlockTime = part.BlockTime
		}
		for k, v := range part.UtxoData {
			merged.UtxoData[k] = append(merged.UtxoData[k], v...)
		}
		for k, v := range part.IncomeData {
			merged.IncomeData[k] = append(merged.IncomeData[k], v...)
		}
		for k, v := range part.SpendData {
			merged.SpendData[k] = append(merged.SpendData[k], v...)
		}
	}
	part, err := LoadFBlockPart(blockHeight, "", -1)
	if err == nil {
		appendPart(part)
	} else if !errors.Is(err, ErrNoFile) {
		return nil, fmt.Errorf("load blockfile archive: %w", err)
	}
	for _, partType := range []string{"utxo", "spend"} {
		for i := 0; i < 10000; i++ {
			part, err := LoadFBlockPart(blockHeight, partType, i)
			if errors.Is(err, ErrNoFile) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("load blockfile archive part %s/%d: %w", partType, i, err)
			}
			appendPart(part)
		}
	}
	if !found {
		return nil, ErrNoFile
	}
	return merged, nil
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
	if g := idx.getAddressQueryGuard(); g != nil {
		for addr := range block.IncomeData {
			g.InvalidateAddress(addr)
		}
		for addr := range block.SpendData {
			g.InvalidateAddress(addr)
		}
	}
	idx.InvalidateAllValidationCache()

	// MVC swap whitelist rows created by this block: drop the outpoint
	// metadata, then remove the exact income/spend ledger segments. Empty on
	// the archive-fallback rollback path (swap rows are not archived), which
	// leaves stale swap rows behind — reindex cleans those up.
	if idx.swapStore != nil && len(block.SwapPointKeys) > 0 {
		pointKeys := make([]string, len(block.SwapPointKeys))
		for i, point := range block.SwapPointKeys {
			pointKeys[i] = swapPointKeyPrefix + point
		}
		if err := idx.swapStore.BatchDelete(pointKeys); err != nil {
			return fmt.Errorf("swap point batch delete failed: %w", err)
		}
	}
	if idx.swapStore != nil && len(block.SwapIncomeData) > 0 {
		if err := idx.swapStore.BatchDeleteByMap(block.SwapIncomeData); err != nil {
			return fmt.Errorf("swap income batch delete failed: %w", err)
		}
	}
	if idx.swapStore != nil && len(block.SwapSpendData) > 0 {
		if err := idx.swapStore.BatchDeleteByMap(block.SwapSpendData); err != nil {
			return fmt.Errorf("swap spend batch delete failed: %w", err)
		}
	}
	if idx.orderbookStore != nil && len(block.OrderbookPointKeys) > 0 {
		pointKeys := make([]string, len(block.OrderbookPointKeys))
		for i, point := range block.OrderbookPointKeys {
			pointKeys[i] = obPointKeyPrefix + point
		}
		if err := idx.orderbookStore.BatchDelete(pointKeys); err != nil {
			return fmt.Errorf("orderbook point batch delete failed: %w", err)
		}
	}
	if idx.orderbookStore != nil && len(block.OrderbookIncomeData) > 0 {
		if err := idx.orderbookStore.BatchDeleteByMap(block.OrderbookIncomeData); err != nil {
			return fmt.Errorf("orderbook income batch delete failed: %w", err)
		}
	}
	if idx.orderbookStore != nil && len(block.OrderbookSpendData) > 0 {
		if err := idx.orderbookStore.BatchDeleteByMap(block.OrderbookSpendData); err != nil {
			return fmt.Errorf("orderbook spend batch delete failed: %w", err)
		}
	}

	if err := idx.updateConfirmedBalanceIndexes(balanceDeltas, false); err != nil {
		return fmt.Errorf("rollback balance indexes failed: %w", err)
	}
	return nil
}

// HandleReorg rolls back blocks [fromHeight, toHeight] newest-first: the
// chain-rebuilt rollback needs the parent utxoStore rows of each block's
// spends still present, and parents of block H live at heights < H, so
// descending order keeps every parent resolvable until its own block is
// processed.
func (idx *UTXOIndexer) HandleReorg(fromHeight, toHeight int64, bcClient interface{}) error {
	IsHandleReorg = true
	defer func() { IsHandleReorg = false }()
	for i := toHeight; i >= fromHeight; i-- {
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
	if idx.orderbookStore != nil {
		TriggerOrderbookEventReset()
	}

	return nil
}
