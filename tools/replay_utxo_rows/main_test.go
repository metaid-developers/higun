package main

import (
	"testing"

	"github.com/metaid/utxo_indexer/blockchain"
)

func int64Ptr(v int64) *int64 { return &v }

func TestBuildUtxoRow(t *testing.T) {
	detail := &blockchain.TxDetail{
		Confirmed: true,
		BlockTime: int64Ptr(1775915769),
		Outputs: []blockchain.TxOutput{
			{Vout: 0, Address: "", Satoshi: 2019},
			{Vout: 1, Address: "", Satoshi: 2019},
			{Vout: 2, Address: "14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u", Satoshi: 1964953902191},
		},
	}
	got := buildUtxoRow(detail)
	want := ",errAddress@2019@1775915769@0,errAddress@2019@1775915769@1,14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u@1964953902191@1775915769@2"
	if got != want {
		t.Fatalf("buildUtxoRow mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestBuildUtxoRowNoBlockTime(t *testing.T) {
	detail := &blockchain.TxDetail{
		Confirmed: true,
		Outputs:   []blockchain.TxOutput{{Vout: 0, Address: "1abc", Satoshi: 5}},
	}
	got := buildUtxoRow(detail)
	if got != ",1abc@5@0@0" {
		t.Fatalf("expected blockTime fallback 0, got %s", got)
	}
}

func TestBuildUtxoRowEmptyOutputs(t *testing.T) {
	if got := buildUtxoRow(&blockchain.TxDetail{}); got != "," {
		t.Fatalf("expected leading comma for empty outputs, got %q", got)
	}
}

func TestRowHasVoutEntries(t *testing.T) {
	cases := []struct {
		name string
		row  string
		want bool
	}{
		{"healthy 4-field", ",14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u@98597267382@1792752831@0", true},
		{"pure polluted 3-field", ",errAddress@2019@1775915769,14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u@1964953902191@1775915769", false},
		{"mixed prefix then vout", ",errAddress@2019@1775915769,14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u@1964953902191@1775915769@2", true},
		{"empty", "", false},
		{"leading comma only", ",", false},
	}
	for _, c := range cases {
		if got := rowHasVoutEntries([]byte(c.row)); got != c.want {
			t.Errorf("%s: rowHasVoutEntries(%q) = %v, want %v", c.name, c.row, got, c.want)
		}
	}
}
