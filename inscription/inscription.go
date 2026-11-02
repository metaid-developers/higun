// Package inscription detects BTC inscription carriers: outputs that carry
// ordinal/MetaID inscription content. It exists so consumers can exclude
// carrier UTXOs from spend selection by marker instead of the <=1000 satoshi
// amount heuristic, which failed during the 2026-10-28 incident when a wallet
// spent unconfirmed MRC20 reveal carriers as normal change (tx
// c91f54430a2d8d4e06062b1f78bdecc490467b145953b8c1a0712fbcdc0a28b0).
package inscription

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/wire"
)

// Carrier kinds reported to consumers.
const (
	// KindOrdinal is a generic ord-envelope inscription carrier.
	KindOrdinal = "ordinal"
	// KindMetaIDPin is a MetaID protocol inscription (pin, file, note, ...).
	KindMetaIDPin = "metaid-pin"
	// KindMRC20Carrier is a MetaID MRC20 transfer/mint carrier output.
	KindMRC20Carrier = "mrc20-carrier"
)

// HeuristicCarrierMaxSatoshi bounds the fallback rule: when exact sat
// positioning is impossible, outputs at or below this dust bound inherit the
// carrier. 546 is the conventional inscription carrier size.
const HeuristicCarrierMaxSatoshi = 546

// MaxEntriesPerOutput caps the entry list any single output may carry.
// Without it the <=546 heuristic amplifies exponentially: an unknown-offset
// carrier copied to every dust output of a spend is copied again on the
// next hop, and in the 2023 inscription-spam era (thousands of dust outputs
// per block) rows reached 1.3GB and OOM-killed the indexer
// (2026-11-02). Real-world outputs carry 1-3 entries.
const MaxEntriesPerOutput = 64

// MaxEncodedRowBytes bounds a stored carrier row. Rows above this are
// poison from the pre-cap era and are skipped on read and deleted by the
// boot-time shrink pass.
const MaxEncodedRowBytes = 256 * 1024

// Entry is one inscription carried by a UTXO.
type Entry struct {
	ID        string // ordinal-style id "<reveal txid>i<input index>"
	Kind      string // one of the Kind* constants
	SatOffset int64  // offset of the inscription sat inside the carrier UTXO; -1 when unknown (heuristic)
}

// Reveal is an inscription envelope found in a transaction input's witness.
type Reveal struct {
	InputIndex int   // input bearing the envelope
	Pointer    int32 // ord pointer field: output index override, -1 when absent
	Kind       string
}

// ParseReveals scans a transaction's witnesses for inscription envelopes.
// Both the ordinal ("ord") and MetaID ("metaid") envelope headers are
// recognized; they share the OP_0 OP_IF <tag> ... OP_ENDIF wrapper inside the
// spending script. The script sits in the second-to-last element of a taproot
// script-path spend or the trailing element of a P2WSH spend, so every
// non-annex witness item is scanned.
func ParseReveals(tx *wire.MsgTx) []Reveal {
	var reveals []Reveal
	for inputIndex, txIn := range tx.TxIn {
		if len(txIn.Witness) == 0 {
			continue
		}
		last := len(txIn.Witness) - 1
		for itemIdx, item := range txIn.Witness {
			// BIP341 annex: optional final witness element prefixed with 0x50.
			if itemIdx == last && len(item) > 0 && item[0] == 0x50 {
				continue
			}
			kinds, pointers := parseEnvelopes(item)
			for i, kind := range kinds {
				reveals = append(reveals, Reveal{InputIndex: inputIndex, Pointer: pointers[i], Kind: kind})
			}
		}
	}
	return reveals
}

// parseEnvelopes extracts every well-formed ord/metaid envelope from one
// witness item interpreted as a script.
func parseEnvelopes(script []byte) (kinds []string, pointers []int32) {
	if len(script) == 0 {
		return nil, nil
	}
	ops := parseScriptOps(script)
	for i := 0; i+2 < len(ops); i++ {
		if ops[i].opcode != 0x00 || ops[i+1].opcode != 0x63 { // OP_0, OP_IF
			continue
		}
		tag := string(ops[i+2].data)
		if tag != "ord" && tag != "metaid" {
			continue
		}
		var pushes [][]byte
		j := i + 3
		wellFormed := false
		for ; j < len(ops); j++ {
			op := ops[j].opcode
			if op == 0x68 { // OP_ENDIF
				wellFormed = true
				break
			}
			if op > 0x60 { // beyond OP_16: control opcode, malformed envelope
				break
			}
			pushes = append(pushes, ops[j].data)
		}
		if !wellFormed {
			i = j
			continue
		}
		kinds = append(kinds, classifyEnvelope(tag, pushes))
		pointers = append(pointers, envelopePointer(tag, pushes))
		i = j
	}
	return kinds, pointers
}

// scriptOp is one decoded script opcode with its push payload, if any.
type scriptOp struct {
	opcode byte
	data   []byte
}

// parseScriptOps is a minimal script walker: it decodes data pushes (direct,
// OP_PUSHDATA1/2/4, OP_0 and OP_1..OP_16 small ints) and passes every other
// opcode through with a nil payload. Truncated pushes end the scan.
func parseScriptOps(script []byte) []scriptOp {
	var ops []scriptOp
	for i := 0; i < len(script); {
		op := script[i]
		i++
		op1 := scriptOp{opcode: op}
		switch {
		case op == 0x00: // OP_0 pushes an empty byte string
			op1.data = []byte{}
		case op <= 0x4b: // direct push
			if op == 0 || i+int(op) > len(script) {
				if op > 0 {
					return ops
				}
				break
			}
			op1.data = script[i : i+int(op)]
			i += int(op)
		case op == 0x4c || op == 0x4d || op == 0x4e: // OP_PUSHDATA1/2/4
			sizeLen := 1 << (op - 0x4c)
			if i+sizeLen > len(script) {
				return ops
			}
			var size int
			for b := 0; b < sizeLen; b++ {
				size |= int(script[i+b]) << (8 * b)
			}
			i += sizeLen
			if i+size > len(script) {
				return ops
			}
			op1.data = script[i : i+size]
			i += size
		case op >= 0x51 && op <= 0x60: // OP_1..OP_16
			op1.data = []byte{op - 0x50}
		}
		ops = append(ops, op1)
	}
	return ops
}

// classifyEnvelope decides the carrier kind from the envelope tag and pushes.
func classifyEnvelope(tag string, pushes [][]byte) string {
	if tag != "metaid" {
		return KindOrdinal
	}
	// MetaID envelopes carry positional fields; the address and protocol path
	// are one push joined by ':' (e.g. "bc1p...:/ft/mrc20/transfer"), so the
	// MRC20 marker is matched anywhere in the push payload.
	for _, tok := range pushes {
		if strings.Contains(string(tok), "/mrc20/") {
			return KindMRC20Carrier
		}
	}
	return KindMetaIDPin
}

// envelopePointer extracts the ord pointer field (key 2, 32-bit
// little-endian output index); -1 when absent. MetaID envelopes have none.
func envelopePointer(tag string, pushes [][]byte) int32 {
	if tag != "ord" {
		return -1
	}
	for k := 0; k+1 < len(pushes); k += 2 {
		key := pushes[k]
		if len(key) != 1 || key[0] != 2 {
			continue
		}
		val := pushes[k+1]
		switch {
		case len(val) >= 4:
			return int32(binary.LittleEndian.Uint32(val))
		case len(val) == 1:
			return int32(val[0])
		}
		return -1
	}
	return -1
}

// ComputeOutputCarriers resolves which outputs of a transaction carry
// inscriptions. A new envelope lands on the first sat of its input (or on the
// first sat of the ord pointer output); entries carried by spent inputs follow
// their sat to the output that now contains it. When input amounts are
// incomplete, the dust heuristic marks outputs of at most
// HeuristicCarrierMaxSatoshi instead. A carrier sat paid entirely to fees is
// dropped.
func ComputeOutputCarriers(txid string, reveals []Reveal, inputEntries [][]Entry, inputAmounts []int64, outputAmounts []int64) [][]Entry {
	out := make([][]Entry, len(outputAmounts))
	if len(outputAmounts) == 0 {
		return out
	}
	allKnown := len(inputAmounts) > 0
	prefix := make([]int64, len(inputAmounts)+1)
	for i, v := range inputAmounts {
		if v < 0 {
			allKnown = false
		}
		prefix[i+1] = prefix[i] + v
	}

	place := func(e Entry, satPos int64) {
		acc := int64(0)
		for idx, amt := range outputAmounts {
			if satPos < acc+amt {
				e.SatOffset = satPos - acc
				if len(out[idx]) < MaxEntriesPerOutput {
					out[idx] = append(out[idx], e)
				}
				return
			}
			acc += amt
		}
		// The sat went to fees; the carrier is destroyed.
	}
	// heuristic inherits 1:1 onto the FIRST dust output only. Copying to
	// every dust output made the unknown-offset population grow
	// exponentially across chained spends; one landing spot keeps it
	// bounded while still marking a likely carrier.
	heuristic := func(e Entry) {
		for idx, amt := range outputAmounts {
			if amt <= HeuristicCarrierMaxSatoshi {
				if len(out[idx]) < MaxEntriesPerOutput {
					carried := e
					carried.SatOffset = -1
					out[idx] = append(out[idx], carried)
				}
				return
			}
		}
	}

	for _, r := range reveals {
		e := Entry{ID: txid + "i" + strconv.Itoa(r.InputIndex), Kind: r.Kind}
		if r.Pointer >= 0 && int(r.Pointer) < len(outputAmounts) {
			e.SatOffset = 0
			if len(out[r.Pointer]) < MaxEntriesPerOutput {
				out[r.Pointer] = append(out[r.Pointer], e)
			}
			continue
		}
		if !allKnown || r.InputIndex >= len(inputAmounts) {
			heuristic(e)
			continue
		}
		place(e, prefix[r.InputIndex])
	}
	for i, entries := range inputEntries {
		for _, src := range entries {
			if !allKnown || i >= len(inputAmounts) || src.SatOffset < 0 {
				heuristic(src)
				continue
			}
			place(src, prefix[i]+src.SatOffset)
		}
	}
	return out
}

// EntriesToFields splits entries into the id and kind lists exposed on API
// responses.
func EntriesToFields(entries []Entry) (ids, kinds []string) {
	if len(entries) == 0 {
		return nil, nil
	}
	ids = make([]string, 0, len(entries))
	kinds = make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
		kinds = append(kinds, e.Kind)
	}
	return ids, kinds
}

// EncodeEntries serializes entries for carrier-store values: comma-separated
// "id@kind@satOffset" segments.
func EncodeEntries(entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.ID+"@"+e.Kind+"@"+strconv.FormatInt(e.SatOffset, 10))
	}
	return strings.Join(parts, ",")
}

// DecodeEntriesBounded parses a carrier-store value but refuses rows above
// MaxEncodedRowBytes: pre-cap poison rows must never be materialized.
func DecodeEntriesBounded(raw string) []Entry {
	if len(raw) > MaxEncodedRowBytes {
		return nil
	}
	return DecodeEntries(raw)
}

// DecodeEntries parses a carrier-store value. Unparsable segments are skipped.
func DecodeEntries(raw string) []Entry {
	raw = strings.TrimPrefix(raw, ",")
	if raw == "" {
		return nil
	}
	segments := strings.Split(raw, ",")
	entries := make([]Entry, 0, len(segments))
	for _, seg := range segments {
		parts := strings.Split(seg, "@")
		if len(parts) != 3 {
			continue
		}
		offset, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			continue
		}
		entries = append(entries, Entry{ID: parts[0], Kind: parts[1], SatOffset: offset})
	}
	if len(entries) == 0 {
		return nil
	}
	return entries
}
