package inscription

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// Witness items of the real MetaID MRC20 transfer reveal tx
// f12d1aa097046c22ec9555aa916f63518fad05bb9b142d00ae4ecf0e4a51794e
// (block 973526), fetched from mempool.space. Its two 546-sat change outputs
// are the carriers that the 2026-10-28 incident wallet spent as normal change.
const (
	// Stack argument fed to the reveal script (no envelope inside).
	incidentStackItem = "3b0073c750e2012ed8860134d7460719bbd09262fb509ddb0627aeeb7ba24a47e3d2b3f40b48cd4cf77454dbd389e212695fb0f755ec58461e5117b35c61a4fe01"
	// Reveal script: <pubkey> OP_CHECKSIG OP_0 OP_IF "metaid" "hide"
	// <address> ":/ft/mrc20/transfer" "application/json" <mrc20 body> OP_ENDIF
	incidentRevealScript = "20d6ec28aacdc6ceb063e53b983fa8aacd674e9d14c219f54233faf45fa881bfe4ac0063066d657461696404686964654c51626331706634676a3275796a6679747a7a78336830366d39373774767736706c36686779366b6d67796c653237353770637272756b7238733273727679353a2f66742f6d726332302f7472616e736665720000106170706c69636174696f6e2f6a736f6e4c665b7b226964223a22386365353930393138613364343933363331616239643965336262633839653332326633646430383335346166383766393763303732313838313862373866346930222c22616d6f756e74223a2231303030222c22766f7574223a317d5d68"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex fixture: %v", err)
	}
	return b
}

func txWithWitness(t *testing.T, inputCount int, witnessIdx int, witness wire.TxWitness) *wire.MsgTx {
	t.Helper()
	tx := wire.NewMsgTx(2)
	for i := 0; i < inputCount; i++ {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: uint32(i)}})
	}
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x51}))
	if witnessIdx >= 0 {
		tx.TxIn[witnessIdx].Witness = witness
	}
	return tx
}

func TestParseRevealsMetaIDIncident(t *testing.T) {
	tx := txWithWitness(t, 2, 1, wire.TxWitness{
		mustHex(t, incidentStackItem),
		mustHex(t, incidentRevealScript),
	})
	reveals := ParseReveals(tx)
	if len(reveals) != 1 {
		t.Fatalf("expected 1 reveal, got %d", len(reveals))
	}
	r := reveals[0]
	if r.InputIndex != 1 {
		t.Errorf("InputIndex = %d, want 1", r.InputIndex)
	}
	if r.Kind != KindMRC20Carrier {
		t.Errorf("Kind = %q, want %q", r.Kind, KindMRC20Carrier)
	}
	if r.Pointer != -1 {
		t.Errorf("Pointer = %d, want -1", r.Pointer)
	}
}

func TestParseRevealsKeyPathWitnessHasNoEnvelope(t *testing.T) {
	tx := txWithWitness(t, 1, 0, wire.TxWitness{mustHex(t, incidentStackItem)})
	if reveals := ParseReveals(tx); len(reveals) != 0 {
		t.Fatalf("expected no reveals, got %d", len(reveals))
	}
}

func TestParseRevealsOrdEnvelopeWithPointer(t *testing.T) {
	// OP_0 OP_IF "ord" (01 "text/plain") (02 <3 LE>) (00 "hello") OP_ENDIF.
	// Field keys/values are pushes of the key bytes; the pointer value is
	// 4-byte little-endian.
	script := []byte{0x00, 0x63, 0x03, 'o', 'r', 'd',
		0x01, 0x01, // push1 0x01 -> content-type key
		0x0a, 't', 'e', 'x', 't', '/', 'p', 'l', 'a', 'i', 'n',
		0x01, 0x02, // push1 0x02 -> pointer key
		0x04, 0x03, 0x00, 0x00, 0x00, // 4-byte LE of 3
		0x01, 0x00, // push1 0x00 -> body key
		0x05, 'h', 'e', 'l', 'l', 'o',
		0x68}
	tx := txWithWitness(t, 1, 0, wire.TxWitness{script})
	reveals := ParseReveals(tx)
	if len(reveals) != 1 {
		t.Fatalf("expected 1 reveal, got %d", len(reveals))
	}
	if reveals[0].Kind != KindOrdinal {
		t.Errorf("Kind = %q, want %q", reveals[0].Kind, KindOrdinal)
	}
	if reveals[0].Pointer != 3 {
		t.Errorf("Pointer = %d, want 3", reveals[0].Pointer)
	}
}

func TestParseRevealsMetaIDPinPath(t *testing.T) {
	// OP_0 OP_IF "metaid" "/pin" "text/plain" "hello" OP_ENDIF
	script := []byte{0x00, 0x63, 0x06, 'm', 'e', 't', 'a', 'i', 'd',
		0x04, '/', 'p', 'i', 'n',
		0x0a, 't', 'e', 'x', 't', '/', 'p', 'l', 'a', 'i', 'n',
		0x05, 'h', 'e', 'l', 'l', 'o',
		0x68}
	tx := txWithWitness(t, 1, 0, wire.TxWitness{script})
	reveals := ParseReveals(tx)
	if len(reveals) != 1 || reveals[0].Kind != KindMetaIDPin {
		t.Fatalf("expected 1 metaid-pin reveal, got %+v", reveals)
	}
}

// TestComputeOutputCarriersIncidentReplay reproduces the incident reveal tx:
// inputs [546-sat commit carrier, 1270-sat taproot envelope input], outputs
// two 546-sat change outputs. The inherited carrier must land on vout0 and
// the new MRC20 carrier on vout1 — exactly the two UTXOs the wallet lost.
func TestComputeOutputCarriersIncidentReplay(t *testing.T) {
	revealTxid := "f12d1aa097046c22ec9555aa916f63518fad05bb9b142d00ae4ecf0e4a51794e"
	reveals := []Reveal{{InputIndex: 1, Pointer: -1, Kind: KindMRC20Carrier}}
	inputEntries := [][]Entry{
		{{ID: "47808375e0dc13ce76ef02636b37dede638b582e8b43d5904d2f08fe6a21f2adi0", Kind: KindOrdinal, SatOffset: 3}},
		nil,
	}
	inputAmounts := []int64{546, 1270}
	outputAmounts := []int64{546, 546}

	out := ComputeOutputCarriers(revealTxid, reveals, inputEntries, inputAmounts, outputAmounts)

	if len(out[0]) != 1 || out[0][0].ID != "47808375e0dc13ce76ef02636b37dede638b582e8b43d5904d2f08fe6a21f2adi0" || out[0][0].SatOffset != 3 {
		t.Errorf("vout0 = %+v, want inherited carrier with offset 3", out[0])
	}
	wantID := revealTxid + "i1"
	if len(out[1]) != 1 || out[1][0].ID != wantID || out[1][0].Kind != KindMRC20Carrier || out[1][0].SatOffset != 0 {
		t.Errorf("vout1 = %+v, want new MRC20 carrier %s", out[1], wantID)
	}
}

// TestComputeOutputCarriersIncidentSpend replays the incident spend tx
// c91f5443...: both 546-sat carriers consolidated into the 1.35M output.
func TestComputeOutputCarriersIncidentSpend(t *testing.T) {
	carrier0 := Entry{ID: "47808375e0dc13ce76ef02636b37dede638b582e8b43d5904d2f08fe6a21f2adi0", Kind: KindOrdinal, SatOffset: 3}
	carrier1 := Entry{ID: "f12d1aa097046c22ec9555aa916f63518fad05bb9b142d00ae4ecf0e4a51794ei1", Kind: KindMRC20Carrier, SatOffset: 0}
	inputEntries := make([][]Entry, 6)
	inputEntries[2] = []Entry{carrier0}
	inputEntries[3] = []Entry{carrier1}
	inputAmounts := []int64{3214, 479000, 546, 546, 477260, 478260}
	outputAmounts := []int64{1350000, 86900}

	out := ComputeOutputCarriers("c91f54430a2d8d4e06062b1f78bdecc490467b145953b8c1a0712fbcdc0a28b0", nil, inputEntries, inputAmounts, outputAmounts)

	if len(out[0]) != 2 {
		t.Fatalf("vout0 entries = %+v, want both carriers", out[0])
	}
	if out[0][0].ID != carrier0.ID || out[0][0].SatOffset != 482217 {
		t.Errorf("vout0[0] = %+v, want offset 482217", out[0][0])
	}
	if out[0][1].ID != carrier1.ID || out[0][1].SatOffset != 482760 {
		t.Errorf("vout0[1] = %+v, want offset 482760", out[0][1])
	}
	if len(out[1]) != 0 {
		t.Errorf("vout1 should carry nothing, got %+v", out[1])
	}
}

func TestComputeOutputCarriersHeuristicFallback(t *testing.T) {
	reveals := []Reveal{{InputIndex: 0, Pointer: -1, Kind: KindMRC20Carrier}}
	out := ComputeOutputCarriers("tx", reveals, nil, []int64{-1}, []int64{546, 1000})
	if len(out[0]) != 1 || out[0][0].SatOffset != -1 {
		t.Errorf("vout0 = %+v, want heuristic carrier", out[0])
	}
	if len(out[1]) != 0 {
		t.Errorf("vout1 = %+v, want none (above dust bound)", out[1])
	}
}

func TestComputeOutputCarriersHeuristicUnknownOffset(t *testing.T) {
	inputEntries := [][]Entry{{{ID: "legacy", Kind: KindOrdinal, SatOffset: -1}}}
	out := ComputeOutputCarriers("tx", nil, inputEntries, []int64{546}, []int64{546})
	if len(out[0]) != 1 || out[0][0].ID != "legacy" || out[0][0].SatOffset != -1 {
		t.Errorf("vout0 = %+v, want inherited heuristic carrier", out[0])
	}
}

func TestComputeOutputCarriersPointerOverride(t *testing.T) {
	reveals := []Reveal{{InputIndex: 0, Pointer: 1, Kind: KindOrdinal}}
	out := ComputeOutputCarriers("tx", reveals, nil, []int64{10000}, []int64{546, 546})
	if len(out[1]) != 1 || out[1][0].ID != "txi0" || out[1][0].SatOffset != 0 {
		t.Errorf("vout1 = %+v, want pointed carrier", out[1])
	}
	if len(out[0]) != 0 {
		t.Errorf("vout0 = %+v, want none", out[0])
	}
}

func TestComputeOutputCarriersSatToFeeIsDropped(t *testing.T) {
	inputEntries := [][]Entry{{{ID: "x", Kind: KindOrdinal, SatOffset: 500}}}
	out := ComputeOutputCarriers("tx", nil, inputEntries, []int64{1000}, []int64{200})
	for _, entries := range out {
		if len(entries) != 0 {
			t.Fatalf("expected all carriers dropped to fee, got %+v", out)
		}
	}
}

func TestEntriesEncodeDecodeRoundtrip(t *testing.T) {
	entries := []Entry{
		{ID: "aa11i0", Kind: KindOrdinal, SatOffset: 42},
		{ID: "bb22i1", Kind: KindMRC20Carrier, SatOffset: -1},
	}
	decoded := DecodeEntries(EncodeEntries(entries))
	if len(decoded) != len(entries) {
		t.Fatalf("roundtrip len = %d, want %d", len(decoded), len(entries))
	}
	for i := range entries {
		if decoded[i] != entries[i] {
			t.Errorf("entry %d = %+v, want %+v", i, decoded[i], entries[i])
		}
	}
	if DecodeEntries("") != nil || DecodeEntries("garbage") != nil {
		t.Errorf("empty/garbage input should decode to nil")
	}
}

// TestHeuristicInheritanceStaysBounded reproduces the exponential blowup
// that produced 1.3GB carrier rows: a dust output carrying an unknown-offset
// entry is spent into many dust outputs, repeatedly. The chain must stay
// 1:1 and capped, never fan out.
func TestHeuristicInheritanceStaysBounded(t *testing.T) {
	entries := []Entry{{ID: "seed", Kind: KindMRC20Carrier, SatOffset: -1}}
	for hop := 0; hop < 20; hop++ {
		// 200 dust outputs per hop: the pre-fix code multiplied the entry
		// count by 200 each hop (200^20 rows).
		outputAmounts := make([]int64, 200)
		for i := range outputAmounts {
			outputAmounts[i] = 546
		}
		inputEntries := make([][]Entry, 1)
		inputEntries[0] = entries
		out := ComputeOutputCarriers("tx", nil, inputEntries, []int64{546}, outputAmounts)
		total := 0
		for _, o := range out {
			total += len(o)
		}
		if total != 1 {
			t.Fatalf("hop %d: total entries = %d, want exactly 1 (1:1 inheritance)", hop, total)
		}
		entries = nil
		for _, o := range out {
			entries = append(entries, o...)
		}
	}
}

func TestMaxEntriesPerOutputCap(t *testing.T) {
	// 100 known-offset carrier inputs consolidated into one output: the
	// output's list is capped at MaxEntriesPerOutput.
	inputEntries := make([][]Entry, 100)
	inputAmounts := make([]int64, 100)
	for i := range inputEntries {
		inputEntries[i] = []Entry{{ID: fmt.Sprintf("c%03di0", i), Kind: KindOrdinal, SatOffset: 0}}
		inputAmounts[i] = 546
	}
	out := ComputeOutputCarriers("tx", nil, inputEntries, inputAmounts, []int64{100 * 546})
	if len(out[0]) != MaxEntriesPerOutput {
		t.Fatalf("capped entries = %d, want %d", len(out[0]), MaxEntriesPerOutput)
	}
}

func TestDecodeEntriesBounded(t *testing.T) {
	if DecodeEntriesBounded(strings.Repeat("a@b@0,", 100000)) != nil {
		t.Fatal("oversized row must decode to nil")
	}
	if got := DecodeEntriesBounded("a@b@0"); len(got) != 1 {
		t.Fatalf("normal row decoded to %+v", got)
	}
}
