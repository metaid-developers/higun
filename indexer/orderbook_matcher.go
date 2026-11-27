package indexer

import (
	"encoding/hex"
	"log"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/metaid/utxo_indexer/config"
)

// OrderbookScriptMatcher matches locking scripts against a multi-family
// whitelist of MetaContract orderbook contracts (e.g. OrderAskV2 and
// OrderBidV2, each with its own codehash and tail_len).
//
// Grouping by tailLen computes hash160(script[:len-tailLen]) at most once per
// distinct tail length on each output.
type OrderbookScriptMatcher struct {
	// tailGroups maps tailLen -> set of lowercase 40-hex codehashes.
	tailGroups map[int]map[string]struct{}
	tailLens   []int
	allHashes  map[string]struct{}
}

// NewOrderbookScriptMatcher builds a matcher from config. Invalid entries are
// skipped with a log; returns nil when disabled or no valid contracts remain.
func NewOrderbookScriptMatcher(enabled bool, specs []config.OrderbookContractConfig) *OrderbookScriptMatcher {
	if !enabled || len(specs) == 0 {
		return nil
	}
	m := &OrderbookScriptMatcher{
		tailGroups: make(map[int]map[string]struct{}),
		allHashes:  make(map[string]struct{}),
	}
	for _, spec := range specs {
		h := strings.ToLower(strings.TrimSpace(spec.Codehash))
		if len(h) != 40 || !isHex(h) || spec.TailLen <= 0 {
			log.Printf("[Orderbook] skipping invalid contract spec name=%q codehash=%q tail_len=%d", spec.Name, spec.Codehash, spec.TailLen)
			continue
		}
		if _, ok := m.tailGroups[spec.TailLen]; !ok {
			m.tailGroups[spec.TailLen] = make(map[string]struct{})
		}
		m.tailGroups[spec.TailLen][h] = struct{}{}
		m.allHashes[h] = struct{}{}
	}
	if len(m.allHashes) == 0 {
		return nil
	}
	m.tailLens = make([]int, 0, len(m.tailGroups))
	for tl := range m.tailGroups {
		m.tailLens = append(m.tailLens, tl)
	}
	sort.Ints(m.tailLens)
	return m
}

func (m *OrderbookScriptMatcher) Enabled() bool {
	return m != nil && len(m.allHashes) > 0
}

// Match returns (scriptHex, codeHash) when script matches a whitelisted
// orderbook contract family, or ("", "") otherwise.
func (m *OrderbookScriptMatcher) Match(script []byte) (scriptHex, codeHash string) {
	if m == nil || len(script) == 0 {
		return "", ""
	}
	for _, tailLen := range m.tailLens {
		if ch, ok := swapCodeHashHex(script, tailLen); ok {
			if _, hit := m.tailGroups[tailLen][ch]; hit {
				return hex.EncodeToString(script), ch
			}
		}
	}
	return "", ""
}

// MatchHex matches a hex-encoded locking script and returns its matched
// codeHash, or "" when it does not match.
func (m *OrderbookScriptMatcher) MatchHex(scriptHex string) string {
	if m == nil || scriptHex == "" {
		return ""
	}
	raw, err := hex.DecodeString(scriptHex)
	if err != nil {
		return ""
	}
	_, ch := m.Match(raw)
	return ch
}

// HasCodehash reports whether the lowercase 40-hex codehash is whitelisted.
func (m *OrderbookScriptMatcher) HasCodehash(codehash string) bool {
	if m == nil {
		return false
	}
	_, ok := m.allHashes[strings.ToLower(strings.TrimSpace(codehash))]
	return ok
}

var activeOrderbookMatcher atomic.Pointer[OrderbookScriptMatcher]

// SetOrderbookScriptMatcher installs (or clears when nil) the process-wide
// MVC orderbook whitelist matcher.
func SetOrderbookScriptMatcher(m *OrderbookScriptMatcher) {
	activeOrderbookMatcher.Store(m)
}

// OrderbookIndexEnabled reports whether a non-empty orderbook matcher is active.
func OrderbookIndexEnabled() bool {
	return activeOrderbookMatcher.Load().Enabled()
}

// MatchOrderbookOutput runs the active matcher against raw locking script bytes.
func MatchOrderbookOutput(script []byte) (scriptHex, codeHash string) {
	return activeOrderbookMatcher.Load().Match(script)
}

// MatchOrderbookScriptHex returns the matched orderbook codeHash for a hex script.
func MatchOrderbookScriptHex(scriptHex string) string {
	return activeOrderbookMatcher.Load().MatchHex(scriptHex)
}
