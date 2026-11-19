package indexer

import (
	"errors"
	"sync/atomic"
	"testing"
)

type fakeSpendNodeResolver struct {
	fn func(txID string, index uint32) (string, int64, error)
}

func (f *fakeSpendNodeResolver) ResolveOutpoint(txID string, index uint32) (string, int64, error) {
	return f.fn(txID, index)
}

type fakeSpendNodeCanonicalResolver struct {
	fn func(txID string, index uint32) (string, int64, string, error)
}

func (f *fakeSpendNodeCanonicalResolver) ResolveOutpoint(txID string, index uint32) (string, int64, error) {
	address, amount, _, err := f.fn(txID, index)
	return address, amount, err
}

func (f *fakeSpendNodeCanonicalResolver) ResolveOutpointCanonical(txID string, index uint32) (string, int64, string, error) {
	return f.fn(txID, index)
}

func newFallbackTestIndexer(fn func(txID string, index uint32) (string, int64, error)) *UTXOIndexer {
	i := &UTXOIndexer{}
	i.SetConfirmedSpendNodeResolver(&fakeSpendNodeResolver{fn: fn})
	return i
}

func newCanonicalFallbackTestIndexer(fn func(txID string, index uint32) (string, int64, string, error)) *UTXOIndexer {
	i := &UTXOIndexer{}
	i.SetConfirmedSpendNodeResolver(&fakeSpendNodeCanonicalResolver{fn: fn})
	return i
}

func TestResolveUnresolvedSpendInputsAttributesSpendAndDelta(t *testing.T) {
	i := newFallbackTestIndexer(func(txID string, index uint32) (string, int64, error) {
		return "1OwnerAddr", 19993183, nil
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got, rewrites := i.resolveUnresolvedSpendInputs([]string{"2cd95800aa:198"}, addressResult, deltas, 196758)

	if got != 1 {
		t.Fatalf("expected 1 resolved, got %d", got)
	}
	pts := addressResult["1OwnerAddr"]
	if len(pts) != 1 || pts[0] != "2cd95800aa:198" {
		t.Fatalf("expected point under owner address, got %v", pts)
	}
	if len(rewrites) != 0 {
		t.Fatalf("expected no canonical rewrites without canonicalizing resolver, got %v", rewrites)
	}
	d, ok := deltas["1OwnerAddr"]
	if !ok || d.BalanceSatoshi != -19993183 || d.UTXOCount != -1 {
		t.Fatalf("expected balance delta -19993183/-1, got %+v", d)
	}
	if atomic.LoadInt64(&i.spendFallbackResolved) != 1 {
		t.Fatalf("expected resolved counter 1, got %d", atomic.LoadInt64(&i.spendFallbackResolved))
	}
}

func TestResolveUnresolvedSpendInputsFailureKeepsUnresolved(t *testing.T) {
	i := newFallbackTestIndexer(func(txID string, index uint32) (string, int64, error) {
		return "", 0, errors.New("rpc 500")
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got, rewrites := i.resolveUnresolvedSpendInputs([]string{"9a4c6311aa:8"}, addressResult, deltas, 196758)

	if got != 0 {
		t.Fatalf("expected 0 resolved on failure, got %d", got)
	}
	if len(addressResult) != 0 || len(deltas) != 0 {
		t.Fatalf("expected no attribution on failure, got %v / %v", addressResult, deltas)
	}
	if len(rewrites) != 0 {
		t.Fatalf("expected no rewrites on failure, got %v", rewrites)
	}
	if atomic.LoadInt64(&i.spendFallbackFailures) != 1 {
		t.Fatalf("expected failure counter 1, got %d", atomic.LoadInt64(&i.spendFallbackFailures))
	}
}

func TestResolveUnresolvedSpendInputsCanonicalRewrite(t *testing.T) {
	// MVC aliased tx: wire input references the node txid, income rows are
	// keyed by the public txid. The resolver reports the canonical txid and
	// the caller must record the spend under the public outpoint form while
	// keeping the wire point in addressResult for mempool cleanup keys.
	i := newCanonicalFallbackTestIndexer(func(txID string, index uint32) (string, int64, string, error) {
		return "1OwnerAddr", 5000, "publictxid", nil
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got, rewrites := i.resolveUnresolvedSpendInputs([]string{"nodetxid:3"}, addressResult, deltas, 100)

	if got != 1 {
		t.Fatalf("expected 1 resolved, got %d", got)
	}
	pts := addressResult["1OwnerAddr"]
	if len(pts) != 1 || pts[0] != "nodetxid:3" {
		t.Fatalf("expected wire point kept in addressResult, got %v", pts)
	}
	if rewrites["nodetxid:3"] != "publictxid:3" {
		t.Fatalf("expected rewrite nodetxid:3 -> publictxid:3, got %v", rewrites)
	}
	d, ok := deltas["1OwnerAddr"]
	if !ok || d.BalanceSatoshi != -5000 || d.UTXOCount != -1 {
		t.Fatalf("expected balance delta -5000/-1, got %+v", d)
	}
}

func TestResolveUnresolvedSpendInputsCanonicalSameAsWireNoRewrite(t *testing.T) {
	i := newCanonicalFallbackTestIndexer(func(txID string, index uint32) (string, int64, string, error) {
		return "1OwnerAddr", 1000, "sametxid", nil
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got, rewrites := i.resolveUnresolvedSpendInputs([]string{"sametxid:0"}, addressResult, deltas, 100)

	if got != 1 {
		t.Fatalf("expected 1 resolved, got %d", got)
	}
	if len(rewrites) != 0 {
		t.Fatalf("expected no rewrite when canonical equals wire txid, got %v", rewrites)
	}
}

func TestResolveUnresolvedSpendInputsCapDegrades(t *testing.T) {
	calls := 0
	i := newFallbackTestIndexer(func(txID string, index uint32) (string, int64, error) {
		calls++
		return "1OwnerAddr", 100, nil
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	var points []string
	for n := 0; n < maxSpendNodeFallbackPerBlock+50; n++ {
		points = append(points, string(rune('a'+n%26))+":0")
	}

	got, _ := i.resolveUnresolvedSpendInputs(points, addressResult, deltas, 196758)

	if got != maxSpendNodeFallbackPerBlock {
		t.Fatalf("expected %d resolved, got %d", maxSpendNodeFallbackPerBlock, got)
	}
	if calls != maxSpendNodeFallbackPerBlock {
		t.Fatalf("expected exactly %d RPC calls, got %d", maxSpendNodeFallbackPerBlock, calls)
	}
	if atomic.LoadInt64(&i.spendFallbackSkipped) != 50 {
		t.Fatalf("expected 50 skipped by cap, got %d", atomic.LoadInt64(&i.spendFallbackSkipped))
	}
}

func TestResolveUnresolvedSpendInputsNilResolverNoop(t *testing.T) {
	i := &UTXOIndexer{}
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got, _ := i.resolveUnresolvedSpendInputs([]string{"abc:0"}, addressResult, deltas, 1)

	if got != 0 {
		t.Fatalf("expected noop without resolver, got %d", got)
	}
}

func TestBuildSpendRecordSegmentsCanonicalAndSeparator(t *testing.T) {
	addressResult := map[string][]string{
		"1OwnerAddr": {"nodetxid:3", "plain:1"},
	}
	pointTxMap := map[string]string{
		"nodetxid:3": "spendertx",
		"plain:1":    "spendertx2",
	}
	canonicalRewrites := map[string]string{
		"nodetxid:3": "publictxid:3",
	}

	deleteKeys, rows := buildSpendRecordSegments(addressResult, pointTxMap, canonicalRewrites, "1763400000")

	// Delete keys keep the wire point and carry a trailing separator so the
	// prefix scan cannot catch sibling vouts (P:1 vs P:10).
	if len(deleteKeys) != 2 {
		t.Fatalf("expected 2 delete keys, got %v", deleteKeys)
	}
	foundNodeKey, foundPlainKey := false, false
	for _, key := range deleteKeys {
		if key == "1OwnerAddr_nodetxid:3_" {
			foundNodeKey = true
		}
		if key == "1OwnerAddr_plain:1_" {
			foundPlainKey = true
		}
	}
	if !foundNodeKey || !foundPlainKey {
		t.Fatalf("expected trailing-separator delete keys, got %v", deleteKeys)
	}

	if got := rows["1OwnerAddr"]; len(got) != 2 {
		t.Fatalf("expected 2 spend rows, got %v", got)
	} else {
		if got[0] != "publictxid:3@1763400000@spendertx" {
			t.Fatalf("expected canonical outpoint in spend record, got %q", got[0])
		}
		if got[1] != "plain:1@1763400000@spendertx2" {
			t.Fatalf("expected untouched record for non-rewritten point, got %q", got[1])
		}
	}
}
