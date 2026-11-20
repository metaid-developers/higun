package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The undo mode is the exact inverse of an apply: it removes the marker
// segments recorded for candidates and leaves everything else untouched.
func TestUndoRemovesOnlyMarkerSegments(t *testing.T) {
	env := newRepairTestEnv(t)

	// spend row: two pre-existing real records + one marker record from a
	// previous apply
	existing := ",realtx:1@1700000000@1Spender,realtx:2@1700000001@2Spender,phantomtx:0@1700000002@" + markerDefault
	if err := env.spendStore.Set([]byte(addrA), []byte(existing)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}

	report := scanReport{
		GeneratedAt: 1700000000,
		Candidates: []candidate{
			{Address: addrA, Outpoint: "phantomtx:0", TxID: "phantomtx", Vout: 0, Amount: 100, BlockTime: 1700000002, Kind: kindTxUnknown},
		},
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	inFile := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(inFile, data, 0644); err != nil {
		t.Fatalf("write candidates: %v", err)
	}
	env.close()

	runUndo(env.params, env.dataDir, 1, inFile, []string{addrA}, markerDefault, false)

	verifier := env.reopenSpendStore()
	if verifier == nil {
		t.Fatalf("reopen spend store")
	}
	raw, err := verifier.Get([]byte(addrA))
	if err != nil {
		t.Fatalf("read spend row: %v", err)
	}
	got := stringsSplitSegments(string(raw))
	if len(got) != 2 {
		t.Fatalf("expected 2 remaining records, got %v", got)
	}
	for _, seg := range got {
		if strings.Contains(seg, markerDefault) {
			t.Fatalf("marker segment survived undo: %v", got)
		}
		if !strings.HasPrefix(seg, "realtx:") {
			t.Fatalf("unexpected record survived: %q", seg)
		}
	}
}

func TestUndoDryRunRemovesNothing(t *testing.T) {
	env := newRepairTestEnv(t)
	existing := ",realtx:1@1700000000@1Spender,phantomtx:0@1700000002@" + markerDefault
	if err := env.spendStore.Set([]byte(addrA), []byte(existing)); err != nil {
		t.Fatalf("seed spend: %v", err)
	}

	report := scanReport{
		Candidates: []candidate{
			{Address: addrA, Outpoint: "phantomtx:0", TxID: "phantomtx", Vout: 0, Amount: 100, BlockTime: 1700000002, Kind: kindTxUnknown},
		},
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	inFile := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(inFile, data, 0644); err != nil {
		t.Fatalf("write candidates: %v", err)
	}
	env.close()

	runUndo(env.params, env.dataDir, 1, inFile, []string{addrA}, markerDefault, true)

	verifier := env.reopenSpendStore()
	if verifier == nil {
		t.Fatalf("reopen spend store")
	}
	raw, err := verifier.Get([]byte(addrA))
	if err != nil {
		t.Fatalf("read spend row: %v", err)
	}
	if !strings.Contains(string(raw), markerDefault) {
		t.Fatalf("dry-run must not modify the row, got %q", string(raw))
	}
}
