package storage

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkDedupMergerFinishLargeRow(b *testing.B) {
	const segCount = 337214
	var sb strings.Builder
	sb.Grow(segCount * 87)
	for i := 0; i < segCount; i++ {
		sb.WriteByte(',')
		sb.WriteString(fmt.Sprintf("%064x@0@25000@1764000000", i+1))
	}
	base := []byte(sb.String())

	var delta strings.Builder
	for i := 0; i < 100; i++ {
		delta.WriteByte(',')
		delta.WriteString(fmt.Sprintf("%064x@0@25000@1764000000", i+1)) // duplicate
	}
	for i := 0; i < 100; i++ {
		delta.WriteByte(',')
		delta.WriteString(fmt.Sprintf("%064x@0@25000@1764000000", segCount+i+1)) // new
	}
	newer := []byte(delta.String())

	b.Logf("dedupMerger input: base=%d bytes (%d segs), newer=%d bytes", len(base), segCount, len(newer))
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		m := &dedupMerger{buf: append(make([]byte, 0, len(base)+len(newer)), base...)}
		_ = m.MergeNewer(newer)
		res, closer, err := m.Finish(true)
		if err != nil {
			b.Fatalf("Finish: %v", err)
		}
		if closer != nil {
			_ = closer.Close()
		}
		if len(res) < len(base) {
			b.Fatalf("unexpected result size: %d", len(res))
		}
	}
}
