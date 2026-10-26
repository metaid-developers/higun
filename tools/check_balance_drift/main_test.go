package main

import "testing"

func TestEvaluatePhantomDrift(t *testing.T) {
	// addr1 pre-repair shape: balance 2063.5 MVC / 2 utxos vs chain-validated
	// single utxo of 985.97 MVC.
	r := evaluate("a", 2063551169573, 2, 98597267382, 1, 0)
	if !r.Drift {
		t.Fatalf("expected drift, got %+v", r)
	}
	if r.HiddenSat != 1964953902191 {
		t.Fatalf("hidden = %d, want 1964953902191", r.HiddenSat)
	}
	if r.BoundSat != 1000 {
		t.Fatalf("bound = %d, want 1000", r.BoundSat)
	}
}

func TestEvaluateDustPoolOK(t *testing.T) {
	// 13ZLeYbq shape: 13,322 recorded utxos, 706 survive the dust filter,
	// hidden 19,144 sat is within (13322-706)*1000.
	r := evaluate("a", 74028224516, 13322, 74028205372, 706, 0)
	if r.Drift {
		t.Fatalf("dust pool should not be flagged: %+v", r)
	}
}

func TestEvaluateExactMatch(t *testing.T) {
	r := evaluate("a", 100000, 1, 100000, 1, 0)
	if r.Drift || r.HiddenSat != 0 {
		t.Fatalf("clean address flagged: %+v", r)
	}
}

func TestEvaluateAllDust(t *testing.T) {
	// balance entirely in sub-1000 sat rows hidden from /utxos
	r := evaluate("a", 1500, 2, 0, 0, 0)
	if r.Drift {
		t.Fatalf("all-dust address should pass (hidden within bound): %+v", r)
	}
}

func TestEvaluateBalanceBelowUtxos(t *testing.T) {
	r := evaluate("a", 100, 1, 500, 1, 0)
	if !r.Drift {
		t.Fatalf("negative hidden must be drift: %+v", r)
	}
}

func TestEvaluateTolerance(t *testing.T) {
	r := evaluate("a", 3000, 1, 1000, 1, 2000)
	if r.Drift {
		t.Fatalf("within tolerance: %+v", r)
	}
}
