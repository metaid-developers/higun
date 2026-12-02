package indexer

import (
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metaid/utxo_indexer/common"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
)

type Balance struct {
	ConfirmedBalanceSatoshi uint64  `json:"confirmed_balance_satoshi"`
	ConfirmedBalance        float64 `json:"confirmed_balance"`
	BalanceSatoshi          uint64  `json:"balance_satoshi"`
	Balance                 float64 `json:"balance"`
	UTXOCount               int64   `json:"confirmed_utxo_count"`
	MempoolIncome           int64   `json:"mempool_income_satoshi"`
	MempoolIncomeBTC        float64 `json:"mempool_income"`
	MempoolSpend            int64   `json:"mempool_spend_satoshi"`
	MempoolSpendBTC         float64 `json:"mempool_spend"`
	MempoolUTXOCount        int64   `json:"mempool_utxo_count"`
	UnsafeFeeSatoshi        int64   `json:"unsafe_fee_satoshi"`
	UnsafeFee               float64 `json:"unsafe_fee"`
}

const ctxCheckIntervalMask = 4095 // check ctx.Err() every 4096 segments

// probeAddressRows inspects combined income + spend row byte size without
// copying oversized rows. When threshold <= 0 it returns nil slices and
// heavy=false so the caller performs normal reads. When light (< threshold),
// it returns the already-copied small slices to avoid a second Pebble read.
func (i *UTXOIndexer) probeAddressRows(addrKey []byte, threshold int) (incomeData, spendData []byte, totalBytes int, heavy bool) {
	if threshold <= 0 {
		return nil, nil, 0, false
	}
	var spendSize, incomeSize int
	if i.spendStore != nil {
		data, sz, exceeded, err := i.spendStore.ReadIfUnderLimit(addrKey, threshold)
		if err == nil {
			spendSize = sz
			if exceeded {
				if i.addressStore != nil {
					if incSz, incErr := i.addressStore.GetValueSize(addrKey); incErr == nil {
						incomeSize = incSz
					}
				}
				return nil, nil, spendSize + incomeSize, true
			}
			spendData = data
		}
	}
	remaining := threshold - spendSize
	if remaining < 1 {
		remaining = 1
	}
	if i.addressStore != nil {
		data, sz, exceeded, err := i.addressStore.ReadIfUnderLimit(addrKey, remaining)
		if err == nil {
			incomeSize = sz
			if exceeded {
				return nil, nil, spendSize + incomeSize, true
			}
			incomeData = data
		}
	}
	return incomeData, spendData, spendSize + incomeSize, false
}

func (i *UTXOIndexer) GetBalance(address string, dustThreshold int64) (balanceResult Balance, err error) {
	return i.GetBalanceContext(context.Background(), address, dustThreshold)
}

func (i *UTXOIndexer) GetBalanceContext(ctx context.Context, address string, dustThreshold int64) (Balance, error) {
	bal, _, err := i.GetBalanceWithMeta(ctx, address, dustThreshold)
	return bal, err
}

func (i *UTXOIndexer) GetBalanceWithMeta(ctx context.Context, address string, dustThreshold int64) (Balance, AddressQueryMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Balance{}, AddressQueryMeta{}, err
	}
	guard := i.getAddressQueryGuard()
	key := "balance:" + address + ":" + strconv.FormatInt(dustThreshold, 10)
	val, meta, err := guard.Do(ctx, key, address, estimateBalanceBytes, func(execCtx context.Context) (any, AddressQueryMeta, error) {
		bal, m, computeErr := i.computeBalance(execCtx, address, dustThreshold, guard)
		return bal, m, computeErr
	})
	if err != nil {
		return Balance{}, meta, err
	}
	bal, _ := val.(Balance)
	return bal, meta, nil
}

func (i *UTXOIndexer) computeBalance(ctx context.Context, address string, dustThreshold int64, guard *AddressQueryGuard) (balanceResult Balance, meta AddressQueryMeta, err error) {
	if err = ctx.Err(); err != nil {
		return Balance{}, meta, err
	}
	mempoolIncomeData := map[string]string(nil)
	mempoolSpendData := map[string]string(nil)
	if i.mempoolManager != nil {
		mempoolIncomeData, mempoolSpendData = i.mempoolManager.GetDataByAddress(address)
	}

	noMempoolActivity := len(mempoolIncomeData) == 0 && len(mempoolSpendData) == 0
	// Tracked rows are only trustworthy while something keeps them fresh
	// (ready index or enabled touched-row sync); otherwise they silently go
	// stale and must fall through to the history scan below.
	if i.balanceStore != nil && noMempoolActivity && i.trackedBalanceRowsMaintained() {
		row, rowErr := i.getAddressBalanceRow(address)
		if rowErr == nil {
			if i.isBalanceIndexReady() || row.Tracked {
				confirmedBalance := row.BalanceSatoshi
				balanceResult = Balance{
					ConfirmedBalanceSatoshi: uint64(confirmedBalance),
					ConfirmedBalance:        float64(confirmedBalance) / 1e8,
					BalanceSatoshi:          uint64(confirmedBalance),
					Balance:                 float64(confirmedBalance) / 1e8,
					UTXOCount:               row.UTXOCount,
				}
				return balanceResult, meta, nil
			}
		} else if !errors.Is(rowErr, storage.ErrNotFound) {
			return Balance{}, meta, rowErr
		}
	}

	balanceResult, meta, err = i.getBalanceFromHistoryContext(ctx, address, dustThreshold, guard, mempoolIncomeData, mempoolSpendData)
	if err != nil {
		return Balance{}, meta, err
	}
	if i.balanceStore != nil && noMempoolActivity && !i.isBalanceIndexReady() && i.trackedBalanceRowsMaintained() {
		if cacheErr := i.putTrackedAddressBalance(address, int64(balanceResult.ConfirmedBalanceSatoshi), balanceResult.UTXOCount); cacheErr != nil {
			log.Printf("[BalanceIndex] failed to cache confirmed balance row for %s: %v", address, cacheErr)
		}
	}
	return balanceResult, meta, nil
}

func (i *UTXOIndexer) getBalanceFromHistory(address string, dustThreshold int64) (balanceResult Balance, err error) {
	var mempoolIncomeData, mempoolSpendData map[string]string
	if i.mempoolManager != nil {
		mempoolIncomeData, mempoolSpendData = i.mempoolManager.GetDataByAddress(address)
	}
	bal, _, err := i.getBalanceFromHistoryContext(context.Background(), address, dustThreshold, nil, mempoolIncomeData, mempoolSpendData)
	return bal, err
}

func (i *UTXOIndexer) getBalanceFromHistoryContext(
	ctx context.Context,
	address string,
	dustThreshold int64,
	guard *AddressQueryGuard,
	mempoolIncomeData map[string]string,
	mempoolSpendData map[string]string,
) (balanceResult Balance, meta AddressQueryMeta, err error) {
	if err = ctx.Err(); err != nil {
		return Balance{}, meta, err
	}
	addrKey := []byte(address)

	threshold := guard.HeavyThresholdBytes()
	var data, spendData []byte
	var probedLight bool
	if threshold > 0 {
		incLight, spLight, totalBytes, heavy := i.probeAddressRows(addrKey, threshold)
		meta.RowBytes = totalBytes
		meta.Heavy = heavy
		if heavy {
			release, acqErr := guard.AcquireHeavy(ctx)
			if acqErr != nil {
				return Balance{}, meta, acqErr
			}
			defer release()
		} else {
			data = incLight
			spendData = spLight
			probedLight = true
		}
	}

	var income int64
	var spend int64
	var mempoolIncome int64
	var mempoolSpend int64
	var mempoolUtxoCount int64
	var utxoCount int64
	var unsafeFee int64

	// Pre-extract mempool spend keys (typically tiny) so we only track amounts
	// for outpoints actually spent in mempool instead of storing all confirmed
	// outpoints in a second giant map.
	var mempoolSpendMap map[string]struct{}
	var mempoolSpendSet outpointSet
	var mempoolSpendAmounts map[string]int64
	if i.mempoolManager != nil && len(mempoolSpendData) > 0 {
		mempoolSpendMap = getUtxoFromMempoolSpendMap(mempoolSpendData)
		if len(mempoolSpendMap) > 0 {
			mempoolSpendSet = newOutpointSet(len(mempoolSpendMap))
			for txPoint := range mempoolSpendMap {
				mempoolSpendSet.addStringPoint(txPoint)
			}
			mempoolSpendAmounts = make(map[string]int64, len(mempoolSpendMap))
		}
	}

	var spendSet outpointSet
	spendBytes := 0
	scanSpend := func(raw []byte) error {
		spendBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		spendSet = newOutpointSet(estimateCommaItems(raw))
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			point := firstAtField(seg)
			if len(point) == 0 {
				return nil
			}
			spendSet.addPointBytes(point)
			return nil
		})
	}
	if probedLight {
		if err = scanSpend(spendData); err != nil {
			return Balance{}, meta, err
		}
	} else if i.spendStore != nil {
		vErr := i.spendStore.ViewWithShard(addrKey, scanSpend)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return Balance{}, meta, ctx.Err()
			}
		}
	}

	var incomeSet outpointSet
	incomeBytes := 0
	hasMempoolSpends := len(mempoolSpendMap) > 0
	scanIncome := func(raw []byte) error {
		incomeBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		incomeSet = newOutpointSet(estimateCommaItems(raw))
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			txidBytes, voutBytes, amtBytes, ok := splitAt3(seg)
			if !ok {
				return nil
			}
			if cKey, isCompact := makeCompactOutpointBytes(txidBytes, voutBytes); isCompact {
				if incomeSet.checkAndAddCompact(cKey) {
					return nil
				}
				in, parseOK := parseInt64Bytes(amtBytes)
				if !parseOK {
					return nil
				}
				if spendSet.hasCompact(cKey) {
					spend += in
				} else {
					if in < dustThreshold {
						unsafeFee += in
					}
					utxoCount++
				}
				income += in
				if hasMempoolSpends && mempoolSpendSet.hasCompact(cKey) {
					mempoolSpendAmounts[string(txidBytes)+":"+string(voutBytes)] = in
				}
				return nil
			}
			if incomeSet.hasBytes(txidBytes, voutBytes) {
				return nil
			}
			incomeSet.addBytes(txidBytes, voutBytes)

			in, parseOK := parseInt64Bytes(amtBytes)
			if !parseOK {
				return nil
			}
			if spendSet.hasBytes(txidBytes, voutBytes) {
				spend += in
			} else {
				if in < dustThreshold {
					unsafeFee += in
				}
				utxoCount++
			}
			income += in
			if hasMempoolSpends && mempoolSpendSet.hasBytes(txidBytes, voutBytes) {
				mempoolSpendAmounts[string(txidBytes)+":"+string(voutBytes)] = in
			}
			return nil
		})
	}
	if probedLight {
		if err = scanIncome(data); err != nil {
			return Balance{}, meta, err
		}
	} else if i.addressStore != nil {
		vErr := i.addressStore.ViewWithShard(addrKey, scanIncome)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return Balance{}, meta, ctx.Err()
			}
		}
		meta.RowBytes = incomeBytes + spendBytes
	}
	if err = ctx.Err(); err != nil {
		return Balance{}, meta, err
	}
	balance := income - spend
	btcBalance := float64(balance) / 1e8

	var mempoolIncomeList []common.Utxo
	if i.mempoolManager != nil {
		mempoolIncomeList = getUtxoFromMempoolIncomeMap(mempoolIncomeData)
	}

	for _, utxo := range mempoolIncomeList {
		in, parseErr := strconv.ParseInt(utxo.Amount, 10, 64)
		if parseErr != nil {
			continue
		}
		if incomeSet.hasStringPoint(utxo.TxID) {
			continue
		}
		if spendSet.hasStringPoint(utxo.TxID) {
			continue
		}
		mempoolIncome += in
		if in < dustThreshold {
			unsafeFee += in
		}
		if hasMempoolSpends {
			if _, ok := mempoolSpendMap[utxo.TxID]; ok {
				mempoolSpendAmounts[utxo.TxID] = in
			}
		}
	}
	for txPoint := range mempoolSpendMap {
		if spendSet.hasStringPoint(txPoint) {
			continue
		}
		if amount, exists := mempoolSpendAmounts[txPoint]; exists {
			mempoolSpend += amount
			mempoolUtxoCount++
			if amount < dustThreshold {
				unsafeFee -= amount
			}
		}
	}
	lastBalance := balance + mempoolIncome - mempoolSpend
	balanceResult = Balance{
		ConfirmedBalanceSatoshi: uint64(balance),
		ConfirmedBalance:        btcBalance,
		Balance:                 float64(lastBalance) / 1e8,
		BalanceSatoshi:          uint64(lastBalance),
		UTXOCount:               utxoCount,
		MempoolIncome:           mempoolIncome,
		MempoolIncomeBTC:        float64(mempoolIncome) / 1e8,
		MempoolSpend:            mempoolSpend,
		MempoolSpendBTC:         float64(mempoolSpend) / 1e8,
		MempoolUTXOCount:        mempoolUtxoCount,
		UnsafeFeeSatoshi:        unsafeFee,
		UnsafeFee:               float64(unsafeFee) / 1e8,
	}
	return balanceResult, meta, nil
}
func getUtxoFromMempoolIncomeMap(data map[string]string) (mempoolIncomeList []common.Utxo) {
	//eg: data: map[bcrt1q2mvt4fkmp94hd2tx9ruj8g7na53kp4mqrq7n3n_927ba3f10f7003b3bc023cc12d047ec76c0984a669523407af6760afa3153b06:1_1763563228:69999577]
	seen := make(map[string]struct{}, len(data))
	for k, v := range data {
		arr := strings.Split(k, "_")
		if len(arr) < 2 {
			continue
		}
		if _, exists := seen[arr[1]]; exists {
			continue
		}
		seen[arr[1]] = struct{}{}
		mempoolIncomeList = append(mempoolIncomeList, common.Utxo{
			TxID:    arr[1],
			Address: arr[0],
			Amount:  v,
		})
	}
	return
}
func getUtxoFromMempoolSpendMap(data map[string]string) (mempoolSpendMap map[string]struct{}) {
	//eg:map[bcrt1q2mvt4fkmp94hd2tx9ruj8g7na53kp4mqrq7n3n_0cbdc69518369cb83dcb22ceaac08cd2164cc1d2bb391b0eeda8fff375309153:1_1763563228:]
	mempoolSpendMap = make(map[string]struct{})
	for k := range data {
		arr := strings.Split(k, "_")
		if len(arr) < 2 {
			continue
		}
		mempoolSpendMap[arr[1]] = struct{}{}
	}
	return mempoolSpendMap
}
func (i *UTXOIndexer) GetUTXOs(address string) (result []UTXO, err error) {
	return i.GetUTXOsContext(context.Background(), address)
}

func (i *UTXOIndexer) GetUTXOsContext(ctx context.Context, address string) ([]UTXO, error) {
	utxos, _, err := i.GetUTXOsWithMeta(ctx, address)
	return utxos, err
}

func (i *UTXOIndexer) GetUTXOsWithMeta(ctx context.Context, address string) ([]UTXO, AddressQueryMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, AddressQueryMeta{}, err
	}
	guard := i.getAddressQueryGuard()
	key := "utxos:" + address
	val, meta, err := guard.Do(ctx, key, address, estimateUTXOsBytes, func(execCtx context.Context) (any, AddressQueryMeta, error) {
		utxos, m, computeErr := i.computeUTXOs(execCtx, address, guard)
		return utxos, m, computeErr
	})
	if err != nil {
		return nil, meta, err
	}
	utxos, _ := val.([]UTXO)
	if guard != nil {
		utxos = cloneUTXOs(utxos)
	}
	return utxos, meta, nil
}

func (i *UTXOIndexer) computeUTXOs(ctx context.Context, address string, guard *AddressQueryGuard) (result []UTXO, meta AddressQueryMeta, err error) {
	if err = ctx.Err(); err != nil {
		return nil, meta, err
	}
	// 1. Probe row sizes before copying large values; gate heavy rows behind semaphore
	addrKey := []byte(address)
	threshold := guard.HeavyThresholdBytes()
	var data, spendData []byte
	var probedLight bool
	if threshold > 0 {
		incLight, spLight, totalBytes, heavy := i.probeAddressRows(addrKey, threshold)
		meta.RowBytes = totalBytes
		meta.Heavy = heavy
		if heavy {
			release, acqErr := guard.AcquireHeavy(ctx)
			if acqErr != nil {
				return nil, meta, acqErr
			}
			defer release()
		} else {
			data = incLight
			spendData = spLight
			probedLight = true
		}
	}

	var mempoolIncomeList []common.Utxo
	var mempoolSpendMap map[string]struct{}
	if i.mempoolManager != nil {
		mempoolIncomeData, mempoolSpendData := i.mempoolManager.GetDataByAddress(address)
		mempoolIncomeList = getUtxoFromMempoolIncomeMap(mempoolIncomeData)
		if len(mempoolSpendData) > 0 {
			mempoolSpendMap = getUtxoFromMempoolSpendMap(mempoolSpendData)
		}
	}

	// Build unified spent outpoint set (confirmed + mempool spends) FIRST so
	// we can skip spent confirmed outputs during streaming without allocating
	// intermediate UTXO structs or txid strings.
	var spendSet outpointSet
	spendBytes := 0
	scanSpend := func(raw []byte) error {
		spendBytes = len(raw)
		hint := estimateCommaItems(raw) + len(mempoolSpendMap)
		if hint > 0 {
			spendSet = newOutpointSet(hint)
		}
		if len(raw) == 0 {
			return nil
		}
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			point := firstAtField(seg)
			if len(point) == 0 {
				return nil
			}
			spendSet.addPointBytes(point)
			return nil
		})
	}
	if probedLight {
		if err = scanSpend(spendData); err != nil {
			return nil, meta, err
		}
	} else if i.spendStore != nil {
		vErr := i.spendStore.ViewWithShard(addrKey, scanSpend)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return nil, meta, ctx.Err()
			}
		}
	}
	if len(mempoolSpendMap) > 0 {
		if !spendSet.initialized() {
			spendSet = newOutpointSet(len(mempoolSpendMap))
		}
		for txPoint := range mempoolSpendMap {
			spendSet.addStringPoint(txPoint)
		}
	}

	// Seed incomeSet with mempool UTXOs first (preserving mempool-over-confirmed precedence).
	var incomeSet outpointSet
	if len(mempoolIncomeList) > 0 {
		incomeSet = newOutpointSet(len(mempoolIncomeList))
		for _, utxo := range mempoolIncomeList {
			colon := strings.IndexByte(utxo.TxID, ':')
			if colon <= 0 || colon+1 >= len(utxo.TxID) {
				continue
			}
			txID := utxo.TxID[:colon]
			idxStr := utxo.TxID[colon+1:]
			// Match original strings.Split(utxo.TxID, ":") behavior taking first two parts.
			if nextColon := strings.IndexByte(idxStr, ':'); nextColon >= 0 {
				idxStr = idxStr[:nextColon]
			}
			amount, parseErr := strconv.ParseInt(utxo.Amount, 10, 64)
			if parseErr != nil {
				continue
			}
			incomeSet.addStringPoint(utxo.TxID)
			if !spendSet.hasSplit(txID, idxStr) {
				result = append(result, UTXO{
					TxID:      txID,
					Index:     idxStr,
					Amount:    uint64(amount),
					IsMempool: true,
				})
			}
		}
	}

	// Stream confirmed incomes directly from Pebble view without full-row copy.
	incomeBytes := 0
	scanIncome := func(raw []byte) error {
		incomeBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		estIncome := estimateCommaItems(raw)
		if !incomeSet.initialized() {
			incomeSet = newOutpointSet(estIncome)
		}
		// Pre-size result slice conservatively when we expect many live UTXOs.
		estLive := estIncome - spendSet.lenCompact()
		if estLive > 64 && cap(result) < len(result)+estLive {
			grown := make([]UTXO, len(result), len(result)+estLive)
			copy(grown, result)
			result = grown
		}
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			txidBytes, voutBytes, amtBytes, ok := splitAt3(seg)
			if !ok {
				return nil
			}
			if cKey, isCompact := makeCompactOutpointBytes(txidBytes, voutBytes); isCompact {
				if incomeSet.checkAndAddCompact(cKey) {
					return nil
				}
				in, parseOK := parseInt64Bytes(amtBytes)
				if !parseOK {
					return nil
				}
				if spendSet.hasCompact(cKey) {
					return nil
				}
				if in <= 1000 {
					return nil
				}
				result = append(result, UTXO{
					TxID:      string(txidBytes),
					Index:     formatVoutBytes(voutBytes),
					Amount:    uint64(in),
					IsMempool: false,
				})
				return nil
			}
			if incomeSet.hasBytes(txidBytes, voutBytes) {
				return nil
			}
			incomeSet.addBytes(txidBytes, voutBytes)

			in, parseOK := parseInt64Bytes(amtBytes)
			if !parseOK {
				return nil
			}
			if spendSet.hasBytes(txidBytes, voutBytes) {
				return nil
			}
			if in <= 1000 {
				return nil
			}
			result = append(result, UTXO{
				TxID:      string(txidBytes),
				Index:     formatVoutBytes(voutBytes),
				Amount:    uint64(in),
				IsMempool: false,
			})
			return nil
		})
	}
	if probedLight {
		if err = scanIncome(data); err != nil {
			return nil, meta, err
		}
	} else if i.addressStore != nil {
		vErr := i.addressStore.ViewWithShard(addrKey, scanIncome)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return nil, meta, ctx.Err()
			}
		}
		meta.RowBytes = incomeBytes + spendBytes
	}
	if err = ctx.Err(); err != nil {
		return nil, meta, err
	}
	i.decorateUTXOs(result)
	filtered, valErr := i.filterConfirmedUTXOsWithValidatorContext(ctx, address, result, &meta)
	return filtered, meta, valErr
}

func (i *UTXOIndexer) filterConfirmedUTXOsWithValidator(address string, utxos []UTXO) ([]UTXO, error) {
	return i.filterConfirmedUTXOsWithValidatorContext(context.Background(), address, utxos, nil)
}

func (i *UTXOIndexer) filterConfirmedUTXOsWithValidatorContext(ctx context.Context, address string, utxos []UTXO, meta *AddressQueryMeta) ([]UTXO, error) {
	if !i.validateConfirmedUTXOs || i.utxoValidator == nil || len(utxos) == 0 {
		return utxos, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	valCache, maxPerReq, rpcBatchSize := i.getUTXOValidationSettings()
	keep := make([]bool, len(utxos))
	type pendingValidation struct {
		idx  int
		vout uint32
	}
	toCheck := make([]pendingValidation, 0, len(utxos))
	cacheHits := 0
	skipped := 0

	for idx, utxo := range utxos {
		if utxo.IsMempool {
			keep[idx] = true
			continue
		}
		vout64, parseErr := strconv.ParseUint(utxo.Index, 10, 32)
		if parseErr != nil {
			return nil, fmt.Errorf("parse confirmed utxo index %s:%s: %w", utxo.TxID, utxo.Index, parseErr)
		}
		vout := uint32(vout64)
		if valCache != nil {
			if cachedUnspent, ok := valCache.get(utxo.TxID, vout, address, utxo.Amount); ok {
				keep[idx] = cachedUnspent
				cacheHits++
				continue
			}
		}
		if maxPerReq > 0 && len(toCheck) >= maxPerReq {
			keep[idx] = true
			skipped++
			continue
		}
		toCheck = append(toCheck, pendingValidation{idx: idx, vout: vout})
	}
	if skipped > 0 {
		i.utxoValidationSkippedTotal.Add(int64(skipped))
	}

	if len(toCheck) > 0 {
		valCtx, valCancel := context.WithCancel(ctx)
		defer valCancel()

		var wg sync.WaitGroup
		var errOnce sync.Once
		var firstErr error
		setErr := func(err error) {
			if err == nil {
				return
			}
			errOnce.Do(func() {
				firstErr = err
				valCancel()
			})
		}

		batchValidator, canBatch := i.utxoValidator.(ConfirmedUTXOBatchValidator)
		if canBatch && rpcBatchSize > 1 {
			type batchChunk struct {
				entries []pendingValidation
			}
			chunkCount := (len(toCheck) + rpcBatchSize - 1) / rpcBatchSize
			chunks := make(chan batchChunk, chunkCount)
			for start := 0; start < len(toCheck); start += rpcBatchSize {
				end := start + rpcBatchSize
				if end > len(toCheck) {
					end = len(toCheck)
				}
				chunks <- batchChunk{entries: toCheck[start:end]}
			}
			close(chunks)

			workers := i.utxoValidationWorkers
			if workers <= 0 {
				workers = 8
			}
			if workers > chunkCount {
				workers = chunkCount
			}
			for worker := 0; worker < workers; worker++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-valCtx.Done():
							return
						case chunk, ok := <-chunks:
							if !ok {
								return
							}
							if valCtx.Err() != nil {
								return
							}
							reqItems := make([]UTXOValidationItem, len(chunk.entries))
							for k, entry := range chunk.entries {
								u := utxos[entry.idx]
								reqItems[k] = UTXOValidationItem{
									TxID:    u.TxID,
									Index:   entry.vout,
									Address: address,
									Amount:  u.Amount,
								}
							}
							i.utxoValidationRPCCalls.Add(1)
							results, validateErr := batchValidator.ValidateUTXOsBatch(valCtx, reqItems)
							if validateErr != nil {
								setErr(fmt.Errorf("batch validate confirmed utxos (%d items): %w", len(reqItems), validateErr))
								return
							}
							if len(results) != len(chunk.entries) {
								setErr(fmt.Errorf("batch validate confirmed utxos returned %d results for %d items", len(results), len(chunk.entries)))
								return
							}
							for k, entry := range chunk.entries {
								unspent := results[k]
								keep[entry.idx] = unspent
								if valCache != nil {
									u := utxos[entry.idx]
									valCache.set(u.TxID, entry.vout, address, u.Amount, unspent)
								}
							}
						}
					}
				}()
			}
			wg.Wait()
		} else {
			jobs := make(chan pendingValidation, len(toCheck))
			workers := i.utxoValidationWorkers
			if workers <= 0 {
				workers = 8
			}
			if workers > len(toCheck) {
				workers = len(toCheck)
			}
			for worker := 0; worker < workers; worker++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-valCtx.Done():
							return
						case entry, ok := <-jobs:
							if !ok {
								return
							}
							if valCtx.Err() != nil {
								return
							}
							utxo := utxos[entry.idx]
							i.utxoValidationRPCCalls.Add(1)
							unspent, validateErr := i.ValidateConfirmedUTXOContext(valCtx, utxo.TxID, entry.vout, address, utxo.Amount)
							if validateErr != nil {
								setErr(fmt.Errorf("validate confirmed utxo %s:%s: %w", utxo.TxID, utxo.Index, validateErr))
								return
							}
							keep[entry.idx] = unspent
							if valCache != nil {
								valCache.set(utxo.TxID, entry.vout, address, utxo.Amount, unspent)
							}
						}
					}
				}()
			}
		DispatchLoop:
			for _, entry := range toCheck {
				select {
				case <-valCtx.Done():
					break DispatchLoop
				case jobs <- entry:
				}
			}
			close(jobs)
			wg.Wait()
		}

		if firstErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, firstErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	if meta != nil {
		meta.ValidationChecked = len(toCheck)
		meta.ValidationCacheHits = cacheHits
		meta.ValidationSkipped = skipped
	}

	filtered := make([]UTXO, 0, len(utxos))
	var dropped []ValidatorDrop
	for idx, utxo := range utxos {
		if keep[idx] {
			filtered = append(filtered, utxo)
			continue
		}
		vout, perr := strconv.ParseUint(utxo.Index, 10, 32)
		if perr != nil {
			continue
		}
		dropped = append(dropped, ValidatorDrop{TxID: utxo.TxID, Vout: uint32(vout), Amount: int64(utxo.Amount)})
	}
	if len(dropped) > 0 {
		log.Printf("[UTXO] filtered %d stale confirmed UTXOs via node gettxout validation", len(dropped))
		// feed the balance patrol's priority queue: these are exactly the
		// candidate phantoms it should adjudicate first
		i.recordValidatorDrops(address, dropped)
	}
	return filtered, nil
}

func (i *UTXOIndexer) GetSpendUTXOs(address string) (utxos []string, err error) {
	return i.GetSpendUTXOsContext(context.Background(), address)
}

func (i *UTXOIndexer) GetSpendUTXOsContext(ctx context.Context, address string) ([]string, error) {
	utxos, _, err := i.GetSpendUTXOsWithMeta(ctx, address)
	return utxos, err
}

func (i *UTXOIndexer) GetSpendUTXOsWithMeta(ctx context.Context, address string) (utxos []string, meta AddressQueryMeta, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err = ctx.Err(); err != nil {
		return nil, meta, err
	}
	guard := i.getAddressQueryGuard()
	val, meta, err := guard.Do(ctx, "spend:"+address, address, func(v any) int64 {
		list, _ := v.([]string)
		// Account for both slice headers and average spend segment payload.
		return int64(len(list))*160 + 256
	}, func(execCtx context.Context) (any, AddressQueryMeta, error) {
		return i.computeSpendUTXOs(execCtx, address, guard)
	})
	if err != nil {
		return nil, meta, err
	}
	list, _ := val.([]string)
	if meta.CacheHit || meta.Coalesced {
		list = append([]string(nil), list...)
	}
	return list, meta, nil
}

func (i *UTXOIndexer) computeSpendUTXOs(ctx context.Context, address string, guard *AddressQueryGuard) (utxos []string, meta AddressQueryMeta, err error) {
	addrKey := []byte(address)
	threshold := guard.HeavyThresholdBytes()
	var spendData []byte
	var probedLight bool
	if threshold > 0 && i.spendStore != nil {
		lightData, sz, exceeded, rErr := i.spendStore.ReadIfUnderLimit(addrKey, threshold)
		if rErr == nil {
			meta.RowBytes = sz
			meta.Heavy = exceeded
			if exceeded {
				release, acqErr := guard.AcquireHeavy(ctx)
				if acqErr != nil {
					return nil, meta, acqErr
				}
				defer release()
			} else {
				spendData = lightData
				probedLight = true
			}
		}
	}
	scanSpend := func(raw []byte) error {
		meta.RowBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		// Copy once into a single immutable string so returned slices share one
		// backing allocation instead of allocating one heap string per segment.
		s := string(raw)
		utxos = make([]string, 0, estimateCommaItems(raw))
		pos := 0
		if s[0] == ',' {
			pos = 1
		}
		idx := 0
		for pos < len(s) {
			if idx&ctxCheckIntervalMask == 0 {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
			}
			idx++
			rel := strings.IndexByte(s[pos:], ',')
			var seg string
			if rel < 0 {
				seg = s[pos:]
				pos = len(s)
			} else {
				seg = s[pos : pos+rel]
				pos += rel + 1
			}
			if seg != "" {
				utxos = append(utxos, seg)
			}
		}
		return nil
	}
	if probedLight {
		if err = scanSpend(spendData); err != nil {
			return nil, meta, err
		}
		return utxos, meta, nil
	}
	if i.spendStore == nil {
		return nil, meta, nil
	}
	vErr := i.spendStore.ViewWithShard(addrKey, scanSpend)
	if vErr != nil {
		if ctx.Err() != nil {
			return nil, meta, ctx.Err()
		}
		return nil, meta, nil
	}
	return utxos, meta, nil
}

type UTXO struct {
	TxID      string `json:"tx_id"`
	Index     string `json:"index"`
	Amount    uint64 `json:"amount"`
	IsMempool bool   `json:"is_mempool"`
	// Inscription carrier marking; camelCase mirrors the consumer proto's
	// inscriptionIds/inscriptionTypes fields.
	InscriptionIds       []string `json:"inscriptionIds,omitempty"`
	InscriptionTypes     []string `json:"inscriptionTypes,omitempty"`
	IsInscriptionCarrier bool     `json:"isInscriptionCarrier,omitempty"`
}

// decorateUTXOs attaches inscription carrier fields to UTXOs in place.
func (i *UTXOIndexer) decorateUTXOs(utxos []UTXO) {
	if len(utxos) == 0 || i.carrierStore == nil {
		return
	}
	outpoints := make([]string, 0, len(utxos))
	for _, u := range utxos {
		outpoints = append(outpoints, u.TxID+":"+u.Index)
	}
	carriers := i.GetCarrierEntries(outpoints)
	for idx := range utxos {
		entries := carriers[utxos[idx].TxID+":"+utxos[idx].Index]
		if len(entries) == 0 {
			continue
		}
		utxos[idx].InscriptionIds, utxos[idx].InscriptionTypes = inscription.EntriesToFields(entries)
		utxos[idx].IsInscriptionCarrier = true
	}
}

func (i *UTXOIndexer) GetDbUtxoByTx(tx string) ([]byte, error) {
	return i.utxoStore.Get([]byte(tx))
}

// GetMempoolUTXOs queries the UTXOs of an address in the mempool
func (i *UTXOIndexer) GetMempoolUTXOs(address string) (mempoolIncomeList []common.Utxo, mempoolSpendList []common.Utxo, err error) {
	// Check if mempool manager is set
	if i.mempoolManager == nil {
		return nil, nil, fmt.Errorf("Mempool manager not set")
	}

	// Directly use interface method
	mempoolIncomeList, err = i.mempoolManager.GetUTXOsByAddress(address)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to get mempool UTXO: %w", err)
	}
	i.decorateMempoolUTXOs(mempoolIncomeList)
	return
}

// decorateMempoolUTXOs attaches inscription carrier fields to mempool UTXOs
// (Utxo.TxID already holds the full "txid:vout" outpoint).
func (i *UTXOIndexer) decorateMempoolUTXOs(utxos []common.Utxo) {
	if len(utxos) == 0 || i.carrierStore == nil {
		return
	}
	outpoints := make([]string, 0, len(utxos))
	for _, u := range utxos {
		outpoints = append(outpoints, u.TxID)
	}
	carriers := i.GetCarrierEntries(outpoints)
	for idx := range utxos {
		entries := carriers[utxos[idx].TxID]
		if len(entries) == 0 {
			continue
		}
		utxos[idx].InscriptionIds, utxos[idx].InscriptionTypes = inscription.EntriesToFields(entries)
		utxos[idx].IsInscriptionCarrier = true
	}
}

// GetAddressBalance gets the balance of an address
// dustThreshold: 小于此阈值的 UTXO 将被计入 unsafeFee (默认建议 546 或 1000 聪)
func (i *UTXOIndexer) GetAddressBalance(address string, dustThreshold int64) (*Balance, error) {
	// Directly use GetBalance method
	balance, err := i.GetBalance(address, dustThreshold)
	if err != nil {
		return nil, err
	}
	return &balance, nil
}

// GetHistoryUTXOs
func (i *UTXOIndexer) GetHistoryUTXOs(address string, pageStr string, limitStr string) ([]HistoryTx, int64, error) {
	return i.GetHistoryUTXOsWithOptions(address, pageStr, limitStr, "", "desc")
}

func (i *UTXOIndexer) GetHistoryUTXOsWithOptions(address string, pageStr string, limitStr string, confirmedOnlyStr string, sortStr string) ([]HistoryTx, int64, error) {
	txs, total, _, err := i.GetHistoryUTXOsWithMeta(context.Background(), address, pageStr, limitStr, confirmedOnlyStr, sortStr)
	return txs, total, err
}

func (i *UTXOIndexer) GetHistoryUTXOsWithOptionsContext(ctx context.Context, address string, pageStr string, limitStr string, confirmedOnlyStr string, sortStr string) ([]HistoryTx, int64, error) {
	txs, total, _, err := i.GetHistoryUTXOsWithMeta(ctx, address, pageStr, limitStr, confirmedOnlyStr, sortStr)
	return txs, total, err
}

func (i *UTXOIndexer) GetHistoryUTXOsWithMeta(ctx context.Context, address string, pageStr string, limitStr string, confirmedOnlyStr string, sortStr string) ([]HistoryTx, int64, AddressQueryMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, AddressQueryMeta{}, err
	}
	guard := i.getAddressQueryGuard()
	key := "history:" + address
	val, meta, err := guard.Do(ctx, key, address, func(v any) int64 {
		txs, _ := v.([]HistoryTx)
		return int64(len(txs))*192 + 256
	}, func(execCtx context.Context) (any, AddressQueryMeta, error) {
		return i.computeHistoryTxList(execCtx, address, guard)
	})
	if err != nil {
		return nil, 0, meta, err
	}
	txs, _ := val.([]HistoryTx)
	options := normalizeHistoryQueryOptions(pageStr, limitStr, confirmedOnlyStr, sortStr)
	page, total := filterSortPaginateHistoryTxs(txs, options)
	return page, total, meta, nil
}

type HistoryUTXO struct {
	TxID      string `json:"tx_id"`
	Index     string `json:"index"`
	Amount    uint64 `json:"amount"`
	Type      string `json:"type"` // "income" or "spend"
	Timestamp string `json:"timestamp"`
	IsMempool bool   `json:"is_mempool"`
}

func (i *UTXOIndexer) GetHistoryUTXOList(address string) (history []HistoryUTXO, err error) {
	addrKey := []byte(address)
	outpointAmountMap := make(map[string]uint64)

	// 1. Get confirmed Income
	data, _, _ := i.addressStore.GetWithShard(addrKey)
	if data != nil {
		parts := strings.Split(string(data), ",")
		for _, part := range parts {
			incomes := strings.Split(part, "@")
			if len(incomes) < 4 { // Expecting txid@index@amount@time
				continue
			}
			amount, err := strconv.ParseUint(incomes[2], 10, 64)
			if err != nil {
				continue
			}
			timestamp, _ := strconv.ParseInt(incomes[3], 10, 64)
			timeStr := time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")

			outpoint := incomes[0] + ":" + incomes[1]
			outpointAmountMap[outpoint] = amount

			history = append(history, HistoryUTXO{
				TxID:      incomes[0],
				Index:     incomes[1],
				Amount:    amount,
				Type:      "income",
				Timestamp: timeStr,
				IsMempool: false,
			})
		}
	}

	// 2. Get Mempool Data
	if i.mempoolManager != nil {
		mempoolIncomeData, mempoolSpendData := i.mempoolManager.GetDataByAddress(address)

		// Mempool Income
		for k, v := range mempoolIncomeData {
			arr := strings.Split(k, "_")
			if len(arr) < 3 {
				continue
			}
			outpoint := arr[1]
			timestamp, _ := strconv.ParseInt(arr[2], 10, 64)
			timeStr := time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")
			amount, _ := strconv.ParseUint(v, 10, 64)

			outpointParts := strings.Split(outpoint, ":")
			if len(outpointParts) != 2 {
				continue
			}

			outpointAmountMap[outpoint] = amount

			history = append(history, HistoryUTXO{
				TxID:      outpointParts[0],
				Index:     outpointParts[1],
				Amount:    amount,
				Type:      "income",
				Timestamp: timeStr,
				IsMempool: true,
			})
		}

		// Mempool Spend
		for k := range mempoolSpendData {
			arr := strings.Split(k, "_")
			if len(arr) < 3 {
				continue
			}
			outpoint := arr[1]
			timestamp, _ := strconv.ParseInt(arr[2], 10, 64)
			timeStr := time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")

			outpointParts := strings.Split(outpoint, ":")
			if len(outpointParts) != 2 {
				continue
			}

			amount := outpointAmountMap[outpoint] // Might be 0 if not found

			history = append(history, HistoryUTXO{
				TxID:      outpointParts[0],
				Index:     outpointParts[1],
				Amount:    amount,
				Type:      "spend",
				Timestamp: timeStr,
				IsMempool: true,
			})
		}
	}

	// 3. Get confirmed Spend
	spendData, _, err := i.spendStore.GetWithShard(addrKey)
	if err == nil {
		for _, spendTx := range strings.Split(string(spendData), ",") {
			if spendTx == "" {
				continue
			}
			arr := strings.Split(spendTx, "@")
			if len(arr) < 2 {
				continue
			}
			outpoint := arr[0]
			timestamp, _ := strconv.ParseInt(arr[1], 10, 64)
			timeStr := time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")

			outpointParts := strings.Split(outpoint, ":")
			if len(outpointParts) != 2 {
				continue
			}

			amount := outpointAmountMap[outpoint]

			history = append(history, HistoryUTXO{
				TxID:      outpointParts[0],
				Index:     outpointParts[1],
				Amount:    amount,
				Type:      "spend",
				Timestamp: timeStr,
				IsMempool: false,
			})
		}
	}

	// 4. Sort
	sort.Slice(history, func(i, j int) bool {
		return history[i].Timestamp > history[j].Timestamp
	})

	return history, nil
}

type HistoryTx struct {
	TxID          string  `json:"tx_id"`
	Timestamp     string  `json:"time"`
	TimestampUnix int64   `json:"timestamp,omitempty"`
	Income        uint64  `json:"income"`
	Spend         uint64  `json:"spend"`
	Type          string  `json:"type"` // "income", "spend", "mixed"
	IsMempool     bool    `json:"is_mempool"`
	Confirmations *uint64 `json:"confirmations,omitempty"`
	Height        *int64  `json:"height"`
}

type HistoryQueryOptions struct {
	Page          int
	Limit         int
	ConfirmedOnly bool
	Sort          string
}

func normalizeHistoryQueryOptions(pageStr, limitStr, confirmedOnlyStr, sortStr string) HistoryQueryOptions {
	page, err := strconv.Atoi(pageStr)
	if err != nil || page < 1 {
		page = 1
	}

	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	sortOrder := strings.ToLower(strings.TrimSpace(sortStr))
	if sortOrder != "asc" && sortOrder != "desc" {
		sortOrder = "desc"
	}

	return HistoryQueryOptions{
		Page:          page,
		Limit:         limit,
		ConfirmedOnly: isTruthyHistoryOption(confirmedOnlyStr),
		Sort:          sortOrder,
	}
}

func isTruthyHistoryOption(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func filterSortPaginateHistoryTxs(txs []HistoryTx, options HistoryQueryOptions) ([]HistoryTx, int64) {
	page := options.Page
	if page < 1 {
		page = 1
	}
	limit := options.Limit
	if limit < 1 {
		limit = 20
	}

	filtered := make([]HistoryTx, 0, len(txs))
	for _, tx := range txs {
		if options.ConfirmedOnly && tx.IsMempool {
			continue
		}
		filtered = append(filtered, tx)
	}

	sortOrder := strings.ToLower(options.Sort)
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].TimestampUnix == filtered[j].TimestampUnix {
			return filtered[i].TxID < filtered[j].TxID
		}
		if sortOrder == "asc" {
			return filtered[i].TimestampUnix < filtered[j].TimestampUnix
		}
		return filtered[i].TimestampUnix > filtered[j].TimestampUnix
	})

	total := int64(len(filtered))
	if len(filtered) == 0 {
		return []HistoryTx{}, total
	}
	lastPage := 1 + (len(filtered)-1)/limit
	if page > lastPage {
		return []HistoryTx{}, total
	}
	start := (page - 1) * limit
	end := start + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[start:end], total
}

func historyConfirmations(isMempool bool) *uint64 {
	if !isMempool {
		return nil
	}
	var confirmations uint64
	return &confirmations
}

func validHistoryTxID(txid string) bool {
	if len(txid) != 64 {
		return false
	}
	for _, ch := range txid {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

func (i *UTXOIndexer) GetHistoryTxList(address string) (txs []HistoryTx, err error) {
	txs, _, err = i.computeHistoryTxList(context.Background(), address, nil)
	return txs, err
}

func (i *UTXOIndexer) computeHistoryTxList(ctx context.Context, address string, guard *AddressQueryGuard) (txs []HistoryTx, meta AddressQueryMeta, err error) {
	if err = ctx.Err(); err != nil {
		return nil, meta, err
	}
	addrKey := []byte(address)
	threshold := guard.HeavyThresholdBytes()
	var data, spendData []byte
	var probedLight bool
	if threshold > 0 {
		incLight, spLight, totalBytes, heavy := i.probeAddressRows(addrKey, threshold)
		meta.RowBytes = totalBytes
		meta.Heavy = heavy
		if heavy {
			release, acqErr := guard.AcquireHeavy(ctx)
			if acqErr != nil {
				return nil, meta, acqErr
			}
			defer release()
		} else {
			data = incLight
			spendData = spLight
			probedLight = true
		}
	}

	txMap := make(map[string]*HistoryTx)
	var outpointAmountMap outpointUint64Map

	getTx := func(txid string, ts int64, isMempool bool) *HistoryTx {
		if !validHistoryTxID(txid) {
			return nil
		}
		if existing, ok := txMap[txid]; ok {
			return existing
		}
		entry := &HistoryTx{
			TxID:          txid,
			Timestamp:     time.Unix(ts, 0).Format("2006-01-02 15:04:05"),
			TimestampUnix: ts,
			IsMempool:     isMempool,
			Confirmations: historyConfirmations(isMempool),
		}
		txMap[txid] = entry
		return entry
	}

	// 1. Confirmed Income
	incomeBytes := 0
	scanIncome := func(raw []byte) error {
		incomeBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		outpointAmountMap = newOutpointUint64Map(estimateCommaItems(raw))
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			txidBytes, voutBytes, amtBytes, tsBytes, ok := splitAt4(seg)
			if !ok {
				return nil
			}
			amount, parseOK := parseUint64Bytes(amtBytes)
			if !parseOK {
				return nil
			}
			timestamp, _ := parseInt64Bytes(tsBytes)
			outpointAmountMap.setBytes(txidBytes, voutBytes, amount)
			if validHistoryTxIDBytes(txidBytes) {
				if tx := getTx(string(txidBytes), timestamp, false); tx != nil {
					tx.Income += amount
				}
			}
			return nil
		})
	}
	if probedLight {
		if err = scanIncome(data); err != nil {
			return nil, meta, err
		}
	} else if i.addressStore != nil {
		vErr := i.addressStore.ViewWithShard(addrKey, scanIncome)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return nil, meta, ctx.Err()
			}
		}
	}

	// 2. Mempool Data
	if i.mempoolManager != nil {
		mempoolIncomeData, mempoolSpendData := i.mempoolManager.GetDataByAddress(address)
		if len(mempoolIncomeData) > 0 && outpointAmountMap.compact == nil {
			outpointAmountMap = newOutpointUint64Map(len(mempoolIncomeData))
		}

		// Mempool Income
		for k, v := range mempoolIncomeData {
			arr := strings.Split(k, "_")
			if len(arr) < 3 {
				continue
			}
			outpoint := arr[1]
			timestamp, _ := strconv.ParseInt(arr[2], 10, 64)
			amount, _ := strconv.ParseUint(v, 10, 64)

			outpointParts := strings.Split(outpoint, ":")
			if len(outpointParts) == 2 {
				outpointAmountMap.setStringPoint(outpoint, amount)
				if tx := getTx(outpointParts[0], timestamp, true); tx != nil {
					tx.Income += amount
				}
			}
		}

		// Mempool Spend
		for k, v := range mempoolSpendData {
			arr := strings.Split(k, "_")
			if len(arr) < 3 {
				continue
			}
			outpoint := arr[1]
			timestamp, _ := strconv.ParseInt(arr[2], 10, 64)

			amount := outpointAmountMap.getStringPoint(outpoint)

			if validHistoryTxID(v) {
				tx := getTx(v, timestamp, true)
				tx.Spend += amount
			}
		}
	}

	// 3. Confirmed Spend
	spendBytes := 0
	scanSpend := func(raw []byte) error {
		spendBytes = len(raw)
		if len(raw) == 0 {
			return nil
		}
		return forEachCommaSegment(ctx, raw, func(seg []byte) error {
			outpointBytes, tsBytes, spendingTxBytes, ok := splitAt3(seg)
			if !ok {
				return nil
			}
			timestamp, _ := parseInt64Bytes(tsBytes)
			amount := outpointAmountMap.getPointBytes(outpointBytes)
			if validHistoryTxIDBytes(spendingTxBytes) {
				if tx := getTx(string(spendingTxBytes), timestamp, false); tx != nil {
					tx.Spend += amount
				}
			}
			return nil
		})
	}
	if probedLight {
		if err = scanSpend(spendData); err != nil {
			return nil, meta, err
		}
	} else if i.spendStore != nil {
		vErr := i.spendStore.ViewWithShard(addrKey, scanSpend)
		if vErr != nil && !errors.Is(vErr, storage.ErrNotFound) {
			if ctx.Err() != nil {
				return nil, meta, ctx.Err()
			}
		}
		meta.RowBytes = incomeBytes + spendBytes
	}

	// Convert map to slice
	for _, tx := range txMap {
		if tx.Income > 0 && tx.Spend > 0 {
			tx.Type = "mixed"
		} else if tx.Income > 0 {
			tx.Type = "income"
		} else {
			tx.Type = "spend"
		}
		txs = append(txs, *tx)
	}

	sort.Slice(txs, func(i, j int) bool {
		if txs[i].TimestampUnix == txs[j].TimestampUnix {
			return txs[i].TxID < txs[j].TxID
		}
		return txs[i].TimestampUnix > txs[j].TimestampUnix
	})

	return txs, meta, nil
}

// GetIncomeStore 获取addressStore用于查询收入UTXO
func (i *UTXOIndexer) GetIncomeStore() *storage.PebbleStore {
	return i.addressStore
}

// GetSpendStore 获取spendStore用于查询花费UTXO
func (i *UTXOIndexer) GetSpendStore() *storage.PebbleStore {
	return i.spendStore
}

// AddressBalance holds the confirmed balance for one address.
type AddressBalance struct {
	Address        string  `json:"address"`
	BalanceSatoshi int64   `json:"balance_satoshi"`
	Balance        float64 `json:"balance"`
	UTXOCount      int64   `json:"utxo_count"`
}

// richHeap is a min-heap of AddressBalance ordered by BalanceSatoshi (ascending).
// It keeps only the top-N entries during streaming iteration.
type richHeap []AddressBalance

func (h richHeap) Len() int            { return len(h) }
func (h richHeap) Less(i, j int) bool  { return h[i].BalanceSatoshi < h[j].BalanceSatoshi }
func (h richHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *richHeap) Push(x interface{}) { *h = append(*h, x.(AddressBalance)) }
func (h *richHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

const richListDBKey = "rich_list_cache"
const richListLimit = 500

var ErrRichListCacheNotReady = errors.New("rich list cache not ready")

func (i *UTXOIndexer) richListHasIndexedAddresses() bool {
	if i.metaStore == nil {
		return false
	}

	data, err := i.metaStore.Get([]byte("total_address_count"))
	if err != nil {
		return false
	}

	totalAddressCount, err := strconv.ParseUint(string(data), 10, 64)
	if err != nil {
		return false
	}
	return totalAddressCount > 0
}

// GetRichList reads the rich list from the database and returns a paginated slice.
// The database is updated every 4 hours by the background goroutine started via
// StartRichListWarmup. If no data exists yet, an empty list is returned.
func (i *UTXOIndexer) GetRichList(page, pageSize int, dustThreshold int64) (list []AddressBalance, total int64, err error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}

	if i.rankStore != nil {
		list, total, err = i.getRichListFromRankStore(page, pageSize)
		if err == nil || errors.Is(err, ErrRichListCacheNotReady) {
			return
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return
		}
	}

	data, dbErr := i.metaStore.Get([]byte(richListDBKey))
	if dbErr != nil {
		if errors.Is(dbErr, storage.ErrNotFound) {
			if i.richListHasIndexedAddresses() {
				err = ErrRichListCacheNotReady
				return
			}
			list = []AddressBalance{}
			return
		}
		err = fmt.Errorf("read rich list from db: %w", dbErr)
		return
	}

	var all []AddressBalance
	if err = json.Unmarshal(data, &all); err != nil {
		err = fmt.Errorf("parse rich list: %w", err)
		return
	}
	if len(all) == 0 && i.richListHasIndexedAddresses() {
		err = ErrRichListCacheNotReady
		return
	}

	total = int64(len(all))
	offset := (page - 1) * pageSize
	if offset >= int(total) {
		list = []AddressBalance{}
		return
	}
	end := offset + pageSize
	if end > int(total) {
		end = int(total)
	}
	list = all[offset:end]
	return
}

// runRichListScan performs a full streaming scan, builds the top-500 list, and
// writes the result as JSON to the metaStore. It never blocks callers.
func (i *UTXOIndexer) runRichListScan() error {
	h := &richHeap{}
	heap.Init(h)

	// Reuse maps across iterations to avoid per-address allocations.
	spendMap := make(map[string]struct{}, 128)
	seen := make(map[string]struct{}, 128)

	scanErr := i.addressStore.IterateShards(func(rawKey, rawValue []byte) bool {
		clear(spendMap)
		clear(seen)

		spendData, _, _ := i.spendStore.GetWithShard(rawKey)
		if len(spendData) > 0 {
			for _, spendTx := range strings.Split(string(spendData), ",") {
				if spendTx == "" {
					continue
				}
				arr := strings.Split(spendTx, "@")
				if len(arr) >= 1 && arr[0] != "" {
					spendMap[arr[0]] = struct{}{}
				}
			}
		}

		var income, spend, utxoCount int64
		for _, part := range strings.Split(string(rawValue), ",") {
			fields := strings.Split(part, "@")
			if len(fields) < 3 {
				continue
			}
			key := fields[0] + ":" + fields[1]
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			in, e := strconv.ParseInt(fields[2], 10, 64)
			if e != nil {
				continue
			}
			utxoCount++
			income += in
			if _, spent := spendMap[key]; spent {
				spend += in
			}
		}
		balance := income - spend
		if balance <= 0 {
			return true
		}

		entry := AddressBalance{
			Address:        string(rawKey),
			BalanceSatoshi: balance,
			Balance:        float64(balance) / 1e8,
			UTXOCount:      utxoCount - int64(len(spendMap)),
		}
		if h.Len() < richListLimit {
			heap.Push(h, entry)
		} else if balance > (*h)[0].BalanceSatoshi {
			heap.Pop(h)
			heap.Push(h, entry)
		}
		return true
	})
	if scanErr != nil {
		return fmt.Errorf("iterate income store: %w", scanErr)
	}

	// Drain heap into descending slice.
	result := make([]AddressBalance, h.Len())
	for idx := h.Len() - 1; idx >= 0; idx-- {
		result[idx] = heap.Pop(h).(AddressBalance)
	}

	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("marshal rich list: %w", err)
	}
	return i.metaStore.Set([]byte(richListDBKey), data)
}

// StartRichListWarmup starts a background goroutine that runs an initial scan
// immediately and then repeats every 4 hours. If a scan is still running when
// the timer fires, that tick is skipped. The goroutine exits when stopCh is closed.
func (i *UTXOIndexer) StartRichListWarmup(stopCh <-chan struct{}) {
	go func() {
		i.doRichListRefresh()

		ticker := time.NewTicker(4 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				log.Println("[RichList] Stopped")
				return
			case <-ticker.C:
				i.doRichListRefresh()
			}
		}
	}()
}

// doRichListRefresh runs a scan if none is already in progress; otherwise skips.
func (i *UTXOIndexer) doRichListRefresh() {
	if !i.richListRefreshing.CompareAndSwap(0, 1) {
		log.Println("[RichList] Scan still in progress, skipping")
		return
	}
	defer i.richListRefreshing.Store(0)
	log.Println("[RichList] Scan started")
	if err := i.runRichListScan(); err != nil {
		log.Printf("[RichList] Scan error: %v", err)
	} else {
		log.Println("[RichList] Scan complete, DB updated")
	}
}
