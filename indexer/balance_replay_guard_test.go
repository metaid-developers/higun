package indexer

import (
	"testing"
)

// A crash between a block's balance-delta commit and its last_indexed_height
// write replays the block after restart: history merges are idempotent but
// delta application is not, so the replayed income deltas would inflate the
// balance. The one-shot startup guard routes that first application through
// the history rebuild instead, which always yields the correct absolute row.
func TestStartupReplayGuardRebuildsFromHistoryInsteadOfReapplyingDeltas(t *testing.T) {
	idx := newBalanceIndexTestIndexer(t)
	if err := idx.setBalanceIndexReady(true); err != nil {
		t.Fatalf("setBalanceIndexReady: %v", err)
	}

	// History: addr1 received 1000 + 2000 satoshis.
	income := map[string][]string{
		"addr1": {"txA@0@1000@111", "txA@1@2000@111"},
	}
	if err := idx.addressStore.BulkMergeMapConcurrent(&income, 1); err != nil {
		t.Fatalf("seed income history: %v", err)
	}

	// The balance row already reflects those deltas — the deltas were applied
	// before the simulated crash lost the height update.
	if err := idx.putAddressBalance("addr1", 3000, 2); err != nil {
		t.Fatalf("seed balance row: %v", err)
	}

	idx.ArmBalanceReplayGuard()

	// The replayed block applies the same deltas again.
	deltas := map[string]confirmedBalanceDelta{
		"addr1": {BalanceSatoshi: 3000, UTXOCount: 2},
	}
	if err := idx.updateConfirmedBalanceIndexes(deltas, false); err != nil {
		t.Fatalf("updateConfirmedBalanceIndexes with guard armed: %v", err)
	}

	row, err := idx.getAddressBalanceRow("addr1")
	if err != nil {
		t.Fatalf("getAddressBalanceRow: %v", err)
	}
	if row.BalanceSatoshi != 3000 || row.UTXOCount != 2 {
		t.Fatalf("expected rebuilt row 3000/2, got %d/%d (replayed deltas double-counted)", row.BalanceSatoshi, row.UTXOCount)
	}
	if !row.Tracked {
		t.Fatalf("expected rebuilt row to be tracked")
	}

	// The guard is one-shot: the next application takes the fast delta path.
	incomeMore := map[string][]string{
		"addr1": {"txB@0@100@112"},
	}
	if err := idx.addressStore.BulkMergeMapConcurrent(&incomeMore, 1); err != nil {
		t.Fatalf("seed more income: %v", err)
	}
	deltasNext := map[string]confirmedBalanceDelta{
		"addr1": {BalanceSatoshi: 100, UTXOCount: 1},
	}
	if err := idx.updateConfirmedBalanceIndexes(deltasNext, false); err != nil {
		t.Fatalf("updateConfirmedBalanceIndexes after guard consumed: %v", err)
	}
	row, err = idx.getAddressBalanceRow("addr1")
	if err != nil {
		t.Fatalf("getAddressBalanceRow after guard consumed: %v", err)
	}
	if row.BalanceSatoshi != 3100 || row.UTXOCount != 3 {
		t.Fatalf("expected incremental path 3100/3, got %d/%d", row.BalanceSatoshi, row.UTXOCount)
	}
}
