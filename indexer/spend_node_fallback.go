package indexer

import (
	"log"
	"strconv"
	"strings"
	"sync/atomic"
)

// ConfirmedSpendNodeResolver resolves a confirmed outpoint's owner address and
// satoshi amount from an external source (the node's getrawtransaction). It is
// used by processSpend when the local utxoStore row cannot attribute a spend
// (historical rows with drifted/compacted vout entries), so the spend still
// lands in the ledger instead of minting a phantom confirmed balance.
type ConfirmedSpendNodeResolver interface {
	ResolveOutpoint(txID string, index uint32) (address string, amount int64, err error)
}

// ConfirmedSpendCanonicalizer is an optional resolver extension for chains
// with two transaction IDs (MVC: node txid vs public txid). Confirmed income
// rows are keyed by the public txid, but wire inputs reference the node txid,
// so a spend resolved from a wire outpoint must be recorded under the public
// outpoint or the history-based balance paths (income vs spend netting,
// bootstrap, tracked-row rebuild) can never match the pair and mint phantom
// confirmed balances. Resolvers that can compute the canonical txid implement
// this interface; canonicalTxID == "" keeps the wire txid as-is.
type ConfirmedSpendCanonicalizer interface {
	ResolveOutpointCanonical(txID string, index uint32) (address string, amount int64, canonicalTxID string, err error)
}

// maxSpendNodeFallbackPerBlock bounds node RPCs per processSpend call so a
// replay storm degrades to the previous unresolved accounting instead of
// stalling block processing. reindex runs skip the fallback entirely.
const maxSpendNodeFallbackPerBlock = 200

// SetConfirmedSpendNodeResolver wires the node-side fallback used by
// processSpend for inputs the local utxoStore rows cannot resolve.
func (i *UTXOIndexer) SetConfirmedSpendNodeResolver(resolver ConfirmedSpendNodeResolver) {
	if i == nil {
		return
	}
	i.spendNodeResolver = resolver
}

// resolveUnresolvedSpendInputs attributes spends the DB could not resolve by
// asking the node for each outpoint's owner. Successful lookups join
// addressResult and the confirmed balance deltas exactly like DB-resolved
// points, so downstream spend-record and balance handling stays unchanged.
// Failures keep the previous behavior: counted as unresolved and skipped.
//
// When the resolver also implements ConfirmedSpendCanonicalizer, the returned
// canonical txid is reported via canonicalRewrites (wire outpoint -> public
// outpoint) so the caller records the spend under the form the income rows
// use; addressResult keeps the wire points for mempool cleanup keys.
func (i *UTXOIndexer) resolveUnresolvedSpendInputs(unresolvedPoints []string, addressResult map[string][]string, balanceDeltas map[string]confirmedBalanceDelta, blockHeight int64) (resolved int, canonicalRewrites map[string]string) {
	if i == nil || i.spendNodeResolver == nil || len(unresolvedPoints) == 0 {
		return 0, nil
	}
	canonicalizer, _ := i.spendNodeResolver.(ConfirmedSpendCanonicalizer)
	skippedByCap := 0
	for idx, point := range unresolvedPoints {
		if idx >= maxSpendNodeFallbackPerBlock {
			skippedByCap = len(unresolvedPoints) - idx
			break
		}
		colon := strings.LastIndexByte(point, ':')
		if colon <= 0 {
			continue
		}
		vout, err := strconv.ParseUint(point[colon+1:], 10, 32)
		if err != nil {
			continue
		}
		var address, canonicalTxID string
		var amount int64
		if canonicalizer != nil {
			var resolveErr error
			address, amount, canonicalTxID, resolveErr = canonicalizer.ResolveOutpointCanonical(point[:colon], uint32(vout))
			err = resolveErr
		} else {
			var resolveErr error
			address, amount, resolveErr = i.spendNodeResolver.ResolveOutpoint(point[:colon], uint32(vout))
			err = resolveErr
		}
		if err != nil || address == "" || amount < 0 {
			if count := atomic.AddInt64(&i.spendFallbackFailures, 1); count <= 3 || count%100 == 0 {
				log.Printf("[UTXO] spend node fallback failed for %s at height=%d: %v", point, blockHeight, err)
			}
			continue
		}
		addressResult[address] = append(addressResult[address], point)
		if canonicalTxID != "" && canonicalTxID != point[:colon] {
			if canonicalRewrites == nil {
				canonicalRewrites = make(map[string]string)
			}
			canonicalRewrites[point] = canonicalTxID + ":" + point[colon+1:]
		}
		addConfirmedBalanceDelta(balanceDeltas, address, -amount, -1)
		resolved++
		if count := atomic.AddInt64(&i.spendFallbackResolved, 1); count <= 3 || count%100 == 0 {
			log.Printf("[UTXO] spend node fallback resolved %s -> %s (%d sat) at height=%d (total=%d)", point, address, amount, blockHeight, count)
		}
	}
	if skippedByCap > 0 {
		atomic.AddInt64(&i.spendFallbackSkipped, int64(skippedByCap))
		log.Printf("[UTXO] spend node fallback cap %d reached at height=%d, %d points left unresolved", maxSpendNodeFallbackPerBlock, blockHeight, skippedByCap)
	}
	return resolved, canonicalRewrites
}
