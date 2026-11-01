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

func newFallbackTestIndexer(fn func(txID string, index uint32) (string, int64, error)) *UTXOIndexer {
	i := &UTXOIndexer{}
	i.SetConfirmedSpendNodeResolver(&fakeSpendNodeResolver{fn: fn})
	return i
}

func TestResolveUnresolvedSpendInputsAttributesSpendAndDelta(t *testing.T) {
	i := newFallbackTestIndexer(func(txID string, index uint32) (string, int64, error) {
		return "1OwnerAddr", 19993183, nil
	})
	addressResult := make(map[string][]string)
	deltas := make(map[string]confirmedBalanceDelta)

	got := i.resolveUnresolvedSpendInputs([]string{"2cd95800aa:198"}, addressResult, deltas, 196758)

	if got != 1 {
		t.Fatalf("expected 1 resolved, got %d", got)
	}
	pts := addressResult["1OwnerAddr"]
	if len(pts) != 1 || pts[0] != "2cd95800aa:198" {
		t.Fatalf("expected point under owner address, got %v", pts)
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

	got := i.resolveUnresolvedSpendInputs([]string{"9a4c6311aa:8"}, addressResult, deltas, 196758)

	if got != 0 {
		t.Fatalf("expected 0 resolved on failure, got %d", got)
	}
	if len(addressResult) != 0 || len(deltas) != 0 {
		t.Fatalf("expected no attribution on failure, got %v / %v", addressResult, deltas)
	}
	if atomic.LoadInt64(&i.spendFallbackFailures) != 1 {
		t.Fatalf("expected failure counter 1, got %d", atomic.LoadInt64(&i.spendFallbackFailures))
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

	got := i.resolveUnresolvedSpendInputs(points, addressResult, deltas, 196758)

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

	got := i.resolveUnresolvedSpendInputs([]string{"abc:0"}, addressResult, deltas, 1)

	if got != 0 {
		t.Fatalf("expected noop without resolver, got %d", got)
	}
}
