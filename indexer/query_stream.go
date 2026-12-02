package indexer

import (
	"bytes"
	"context"
	"encoding/binary"
	"strconv"
	"strings"
)

// smallVoutStrings avoids per-UTXO string allocation for common output indices.
var smallVoutStrings [256]string

// hexLowerTable maps lowercase ASCII hex digits to 0..15 and all other bytes
// (including uppercase hex) to 0xff so fallback map preserves exact case-sensitive
// string equality.
var hexLowerTable [256]byte

func init() {
	for i := range smallVoutStrings {
		smallVoutStrings[i] = strconv.Itoa(i)
	}
	for i := range hexLowerTable {
		hexLowerTable[i] = 0xff
	}
	for c := byte('0'); c <= '9'; c++ {
		hexLowerTable[c] = c - '0'
	}
	for c := byte('a'); c <= 'f'; c++ {
		hexLowerTable[c] = c - 'a' + 10
	}
}

func formatVoutBytes(b []byte) string {
	if v, ok := parseUint32Bytes(b); ok && v < uint32(len(smallVoutStrings)) {
		// Only return cached string when canonical (no leading zeros like "00").
		s := smallVoutStrings[v]
		if len(b) == len(s) {
			return s
		}
	}
	return string(b)
}

// compactOutpoint is a pointer-free 36-byte key representing a canonical
// 64-lowercase-hex txid and uint32 vout. Because it contains no Go pointers,
// the Go GC skips scanning slots entirely.
type compactOutpoint struct {
	txid [32]byte
	vout uint32
}

func (k *compactOutpoint) hash() uint64 {
	// Mix all 32 bytes of txid + vout quickly without heap allocations.
	h := binary.LittleEndian.Uint64(k.txid[0:8]) ^
		binary.LittleEndian.Uint64(k.txid[8:16]) ^
		binary.LittleEndian.Uint64(k.txid[16:24]) ^
		binary.LittleEndian.Uint64(k.txid[24:32]) ^
		(uint64(k.vout) * 0x9e3779b97f4a7c15)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

type compactSetSlot struct {
	key  compactOutpoint
	used uint32 // 0 = empty, 1 = occupied
}

// flatCompactSet is an open-addressing pointer-free hash set for compactOutpoint.
// Compared to Go's map[compactOutpoint]struct{}, it eliminates generic map
// bucket/reflection overhead and allocates a single noscan slice.
type flatCompactSet struct {
	slots []compactSetSlot
	mask  uint64
	count int
	limit int
}

func nextSetPow2(n int) int {
	if n <= 16 {
		return 16
	}
	p := 16
	for p < n && p > 0 {
		p <<= 1
	}
	if p <= 0 {
		return 1 << 30
	}
	return p
}

func newFlatCompactSet(hint int) flatCompactSet {
	if hint <= 0 {
		return flatCompactSet{}
	}
	// Target <= ~70% load factor (hint * 10 / 7)
	size := nextSetPow2(hint + hint/2 + 1)
	return flatCompactSet{
		slots: make([]compactSetSlot, size),
		mask:  uint64(size - 1),
		limit: (size * 3) / 4,
	}
}

func (f *flatCompactSet) grow() {
	newSize := len(f.slots) * 2
	if newSize < 16 {
		newSize = 16
	}
	newSlots := make([]compactSetSlot, newSize)
	newMask := uint64(newSize - 1)
	for i := range f.slots {
		if f.slots[i].used == 0 {
			continue
		}
		idx := f.slots[i].key.hash() & newMask
		for newSlots[idx].used != 0 {
			idx = (idx + 1) & newMask
		}
		newSlots[idx] = f.slots[i]
	}
	f.slots = newSlots
	f.mask = newMask
	f.limit = (newSize * 3) / 4
}

func (f *flatCompactSet) has(key compactOutpoint) bool {
	if len(f.slots) == 0 {
		return false
	}
	idx := key.hash() & f.mask
	for {
		slot := &f.slots[idx]
		if slot.used == 0 {
			return false
		}
		if slot.key == key {
			return true
		}
		idx = (idx + 1) & f.mask
	}
}

// checkAndAdd returns true if key was already present; otherwise inserts it.
func (f *flatCompactSet) checkAndAdd(key compactOutpoint) bool {
	if len(f.slots) == 0 || f.count >= f.limit {
		f.grow()
	}
	idx := key.hash() & f.mask
	for {
		slot := &f.slots[idx]
		if slot.used == 0 {
			slot.key = key
			slot.used = 1
			f.count++
			return false
		}
		if slot.key == key {
			return true
		}
		idx = (idx + 1) & f.mask
	}
}

func (f *flatCompactSet) add(key compactOutpoint) {
	f.checkAndAdd(key)
}

type outpointSet struct {
	compact  flatCompactSet
	fallback map[string]struct{}
}

func newOutpointSet(hint int) outpointSet {
	if hint <= 0 {
		return outpointSet{}
	}
	return outpointSet{
		compact: newFlatCompactSet(hint),
	}
}

func (s *outpointSet) lenCompact() int {
	return s.compact.count
}

func (s *outpointSet) initialized() bool {
	return len(s.compact.slots) > 0 || s.fallback != nil
}

func (s *outpointSet) addCompact(key compactOutpoint) {
	s.compact.add(key)
}

func (s *outpointSet) hasCompact(key compactOutpoint) bool {
	return s.compact.has(key)
}

func (s *outpointSet) checkAndAddCompact(key compactOutpoint) bool {
	return s.compact.checkAndAdd(key)
}

func (s *outpointSet) addBytes(txid, vout []byte) {
	if key, ok := makeCompactOutpointBytes(txid, vout); ok {
		s.compact.add(key)
		return
	}
	if s.fallback == nil {
		s.fallback = make(map[string]struct{})
	}
	s.fallback[string(txid)+":"+string(vout)] = struct{}{}
}

func (s *outpointSet) addPointBytes(point []byte) {
	colon := bytes.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointBytes(point[:colon], point[colon+1:]); ok {
			s.compact.add(key)
			return
		}
	}
	if s.fallback == nil {
		s.fallback = make(map[string]struct{})
	}
	s.fallback[string(point)] = struct{}{}
}

func (s *outpointSet) addStringPoint(point string) {
	colon := strings.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointStrings(point[:colon], point[colon+1:]); ok {
			s.compact.add(key)
			return
		}
	}
	if s.fallback == nil {
		s.fallback = make(map[string]struct{})
	}
	s.fallback[point] = struct{}{}
}

func (s *outpointSet) hasBytes(txid, vout []byte) bool {
	if key, ok := makeCompactOutpointBytes(txid, vout); ok {
		return s.compact.has(key)
	}
	if s.fallback == nil {
		return false
	}
	_, exists := s.fallback[string(txid)+":"+string(vout)]
	return exists
}

func (s *outpointSet) hasStringPoint(point string) bool {
	colon := strings.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointStrings(point[:colon], point[colon+1:]); ok {
			return s.compact.has(key)
		}
	}
	if s.fallback == nil {
		return false
	}
	_, exists := s.fallback[point]
	return exists
}

func (s *outpointSet) hasSplit(txid, index string) bool {
	if key, ok := makeCompactOutpointStrings(txid, index); ok {
		return s.compact.has(key)
	}
	if s.fallback == nil {
		return false
	}
	_, exists := s.fallback[txid+":"+index]
	return exists
}

type outpointUint64Map struct {
	compact  map[compactOutpoint]uint64
	fallback map[string]uint64
}

func newOutpointUint64Map(hint int) outpointUint64Map {
	if hint < 0 {
		hint = 0
	}
	return outpointUint64Map{
		compact: make(map[compactOutpoint]uint64, hint),
	}
}

func (m *outpointUint64Map) setBytes(txid, vout []byte, val uint64) {
	if key, ok := makeCompactOutpointBytes(txid, vout); ok {
		m.compact[key] = val
		return
	}
	if m.fallback == nil {
		m.fallback = make(map[string]uint64)
	}
	m.fallback[string(txid)+":"+string(vout)] = val
}

func (m *outpointUint64Map) setStringPoint(point string, val uint64) {
	colon := strings.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointStrings(point[:colon], point[colon+1:]); ok {
			m.compact[key] = val
			return
		}
	}
	if m.fallback == nil {
		m.fallback = make(map[string]uint64)
	}
	m.fallback[point] = val
}

func (m *outpointUint64Map) getPointBytes(point []byte) uint64 {
	colon := bytes.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointBytes(point[:colon], point[colon+1:]); ok {
			return m.compact[key]
		}
	}
	if m.fallback == nil {
		return 0
	}
	return m.fallback[string(point)]
}

func (m *outpointUint64Map) getStringPoint(point string) uint64 {
	colon := strings.IndexByte(point, ':')
	if colon > 0 && colon+1 < len(point) {
		if key, ok := makeCompactOutpointStrings(point[:colon], point[colon+1:]); ok {
			return m.compact[key]
		}
	}
	if m.fallback == nil {
		return 0
	}
	return m.fallback[point]
}

func makeCompactOutpointBytes(txid, vout []byte) (compactOutpoint, bool) {
	if len(txid) != 64 || len(vout) == 0 {
		return compactOutpoint{}, false
	}
	// Reject leading-zero non-canonical vouts like "01" so exact string match is preserved.
	if len(vout) > 1 && vout[0] == '0' {
		return compactOutpoint{}, false
	}
	v, ok := parseUint32Bytes(vout)
	if !ok {
		return compactOutpoint{}, false
	}
	var key compactOutpoint
	key.vout = v
	_ = txid[63] // bounds-check elimination
	for i := 0; i < 32; i++ {
		hi := hexLowerTable[txid[i*2]]
		lo := hexLowerTable[txid[i*2+1]]
		if (hi | lo) == 0xff {
			return compactOutpoint{}, false
		}
		key.txid[i] = (hi << 4) | lo
	}
	return key, true
}

func makeCompactOutpointStrings(txid, vout string) (compactOutpoint, bool) {
	if len(txid) != 64 || len(vout) == 0 {
		return compactOutpoint{}, false
	}
	if len(vout) > 1 && vout[0] == '0' {
		return compactOutpoint{}, false
	}
	var v uint64
	for i := 0; i < len(vout); i++ {
		c := vout[i]
		if c < '0' || c > '9' {
			return compactOutpoint{}, false
		}
		v = v*10 + uint64(c-'0')
		if v > 0xffffffff {
			return compactOutpoint{}, false
		}
	}
	var key compactOutpoint
	key.vout = uint32(v)
	for i := 0; i < 32; i++ {
		hi := hexLowerTable[txid[i*2]]
		lo := hexLowerTable[txid[i*2+1]]
		if (hi | lo) == 0xff {
			return compactOutpoint{}, false
		}
		key.txid[i] = (hi << 4) | lo
	}
	return key, true
}

func parseUint32Bytes(b []byte) (uint32, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > 0xffffffff {
			return 0, false
		}
	}
	return uint32(v), true
}

func parseUint64Bytes(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (^uint64(0)-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

func parseInt64Bytes(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
		if len(b) == 1 {
			return 0, false
		}
	} else if b[0] == '+' {
		i = 1
		if len(b) == 1 {
			return 0, false
		}
	}
	var v uint64
	const maxPos = uint64(1<<63 - 1)
	const maxNeg = uint64(1 << 63)
	limit := maxPos
	if neg {
		limit = maxNeg
	}
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (limit-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	if neg {
		return -int64(v), true
	}
	return int64(v), true
}

// forEachCommaSegment streams non-empty comma-delimited segments of data
// without allocating strings or intermediate slices, checking ctx.Err()
// periodically for prompt cancellation.
func forEachCommaSegment(ctx context.Context, data []byte, fn func(seg []byte) error) error {
	if len(data) == 0 {
		return nil
	}
	pos := 0
	if data[0] == ',' {
		pos = 1
	}
	idx := 0
	for pos < len(data) {
		if idx&ctxCheckIntervalMask == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		idx++
		rel := bytes.IndexByte(data[pos:], ',')
		var seg []byte
		if rel < 0 {
			seg = data[pos:]
			pos = len(data)
		} else {
			seg = data[pos : pos+rel]
			pos += rel + 1
		}
		if len(seg) == 0 {
			continue
		}
		if err := fn(seg); err != nil {
			return err
		}
	}
	return nil
}

// splitAt3 extracts the first three '@'-separated fields of seg without allocating.
// Returns ok=false if seg has fewer than 3 fields.
func splitAt3(seg []byte) (f0, f1, f2 []byte, ok bool) {
	i1 := bytes.IndexByte(seg, '@')
	if i1 < 0 {
		return nil, nil, nil, false
	}
	rem1 := seg[i1+1:]
	i2 := bytes.IndexByte(rem1, '@')
	if i2 < 0 {
		return nil, nil, nil, false
	}
	rem2 := rem1[i2+1:]
	i3 := bytes.IndexByte(rem2, '@')
	if i3 < 0 {
		return seg[:i1], rem1[:i2], rem2, true
	}
	return seg[:i1], rem1[:i2], rem2[:i3], true
}

// splitAt4 extracts the first four '@'-separated fields of seg without allocating.
// Returns ok=false if seg has fewer than 4 fields.
func splitAt4(seg []byte) (f0, f1, f2, f3 []byte, ok bool) {
	i1 := bytes.IndexByte(seg, '@')
	if i1 < 0 {
		return nil, nil, nil, nil, false
	}
	rem1 := seg[i1+1:]
	i2 := bytes.IndexByte(rem1, '@')
	if i2 < 0 {
		return nil, nil, nil, nil, false
	}
	rem2 := rem1[i2+1:]
	i3 := bytes.IndexByte(rem2, '@')
	if i3 < 0 {
		return nil, nil, nil, nil, false
	}
	rem3 := rem2[i3+1:]
	i4 := bytes.IndexByte(rem3, '@')
	if i4 < 0 {
		return seg[:i1], rem1[:i2], rem2[:i3], rem3, true
	}
	return seg[:i1], rem1[:i2], rem2[:i3], rem3[:i4], true
}

// firstAtField returns the substring before the first '@' (or the whole seg if none).
func firstAtField(seg []byte) []byte {
	if i := bytes.IndexByte(seg, '@'); i >= 0 {
		return seg[:i]
	}
	return seg
}

func estimateCommaItems(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	return bytes.Count(data, []byte{','}) + 1
}

func validHistoryTxIDBytes(txid []byte) bool {
	if len(txid) != 64 {
		return false
	}
	for _, ch := range txid {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}
