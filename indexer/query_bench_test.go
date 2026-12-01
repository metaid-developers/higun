package indexer

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

const (
	benchMegaAddress       = "1M1AYMf9GqrNGjzJpCqNDP2hvj6ywPsw1G"
	benchMegaIncomeCount   = 446870 // ~38.3MB (85.6 B/seg)
	benchMegaSpendCount    = 337214 // ~46.7MB (138.5 B/seg) -> ~109,656 live UTXOs
)

func buildSyntheticMegaAddressRows(incomeCount, spendCount int) (incomeRow []byte, spendRow []byte) {
	var inc strings.Builder
	inc.Grow(incomeCount * 87)
	var sp strings.Builder
	sp.Grow(spendCount * 145)

	for i := 0; i < incomeCount; i++ {
		txid := fmt.Sprintf("%064x", i+1)
		inc.WriteByte(',')
		inc.WriteString(txid)
		inc.WriteString("@0@25000@1764000000")
	}
	for i := 0; i < spendCount; i++ {
		txid := fmt.Sprintf("%064x", i+1)
		spendTxid := fmt.Sprintf("%064x", i+10000000)
		sp.WriteByte(',')
		sp.WriteString(txid)
		sp.WriteString(":0@1764000100@")
		sp.WriteString(spendTxid)
	}
	return []byte(inc.String()), []byte(sp.String())
}

func setupMegaAddressBenchIndexer(tb testing.TB, incomeCount, spendCount int) (*UTXOIndexer, int, int) {
	tb.Helper()
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{
		Chain:           config.ChainMVC,
		MemUTXOMaxCount: 1000,
	}
	tb.Cleanup(func() {
		config.GlobalConfig = prevCfg
	})

	dataDir := tb.TempDir()
	params := config.IndexerParams{}
	addressStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeIncome, 1)
	if err != nil {
		tb.Fatalf("NewPebbleStore income: %v", err)
	}
	tb.Cleanup(func() { _ = addressStore.Close() })

	spendStore, err := storage.NewPebbleStore(params, dataDir, storage.StoreTypeSpend, 1)
	if err != nil {
		tb.Fatalf("NewPebbleStore spend: %v", err)
	}
	tb.Cleanup(func() { _ = spendStore.Close() })

	incomeRow, spendRow := buildSyntheticMegaAddressRows(incomeCount, spendCount)
	if err := addressStore.Set([]byte(benchMegaAddress), incomeRow); err != nil {
		tb.Fatalf("seed income: %v", err)
	}
	if err := spendStore.Set([]byte(benchMegaAddress), spendRow); err != nil {
		tb.Fatalf("seed spend: %v", err)
	}

	idx := NewUTXOIndexer(params, nil, addressStore, nil, spendStore)
	return idx, len(incomeRow), len(spendRow)
}

func BenchmarkLargeAddressGetUTXOs(b *testing.B) {
	idx, incomeBytes, spendBytes := setupMegaAddressBenchIndexer(b, benchMegaIncomeCount, benchMegaSpendCount)
	b.Logf("synthetic mega-address: income=%d bytes (%d segs), spend=%d bytes (%d segs)",
		incomeBytes, benchMegaIncomeCount, spendBytes, benchMegaSpendCount)

	// Warm Pebble block cache once before timing
	utxos, err := idx.GetUTXOs(benchMegaAddress)
	if err != nil {
		b.Fatalf("warmup GetUTXOs: %v", err)
	}
	if len(utxos) != benchMegaIncomeCount-benchMegaSpendCount {
		b.Fatalf("unexpected live UTXOs: got %d want %d", len(utxos), benchMegaIncomeCount-benchMegaSpendCount)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	durations := make([]time.Duration, 0, b.N)

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		start := time.Now()
		res, err := idx.GetUTXOs(benchMegaAddress)
		if err != nil {
			b.Fatalf("GetUTXOs: %v", err)
		}
		if len(res) != benchMegaIncomeCount-benchMegaSpendCount {
			b.Fatalf("unexpected count: %d", len(res))
		}
		durations = append(durations, time.Since(start))
	}
	b.StopTimer()
	runtime.ReadMemStats(&after)

	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p50 := durations[len(durations)/2]
		p95Idx := (len(durations) * 95) / 100
		if p95Idx >= len(durations) {
			p95Idx = len(durations) - 1
		}
		p95 := durations[p95Idx]
		b.ReportMetric(float64(p50.Milliseconds()), "p50_ms")
		b.ReportMetric(float64(p95.Milliseconds()), "p95_ms")
		b.ReportMetric(float64(after.HeapInuse)/(1024*1024), "heap_inuse_MB")
	}
}

func BenchmarkLargeAddressGetBalance(b *testing.B) {
	idx, incomeBytes, spendBytes := setupMegaAddressBenchIndexer(b, benchMegaIncomeCount, benchMegaSpendCount)
	b.Logf("synthetic mega-address: income=%d bytes (%d segs), spend=%d bytes (%d segs)",
		incomeBytes, benchMegaIncomeCount, spendBytes, benchMegaSpendCount)

	bal, err := idx.GetBalance(benchMegaAddress, 600)
	if err != nil {
		b.Fatalf("warmup GetBalance: %v", err)
	}
	wantCount := int64(benchMegaIncomeCount - benchMegaSpendCount)
	if bal.UTXOCount != wantCount {
		b.Fatalf("unexpected UTXOCount: got %d want %d", bal.UTXOCount, wantCount)
	}

	runtime.GC()
	durations := make([]time.Duration, 0, b.N)
	var after runtime.MemStats

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		start := time.Now()
		res, err := idx.GetBalance(benchMegaAddress, 600)
		if err != nil {
			b.Fatalf("GetBalance: %v", err)
		}
		if res.UTXOCount != wantCount {
			b.Fatalf("unexpected UTXOCount: %d", res.UTXOCount)
		}
		durations = append(durations, time.Since(start))
	}
	b.StopTimer()
	runtime.ReadMemStats(&after)

	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p50 := durations[len(durations)/2]
		p95Idx := (len(durations) * 95) / 100
		if p95Idx >= len(durations) {
			p95Idx = len(durations) - 1
		}
		p95 := durations[p95Idx]
		b.ReportMetric(float64(p50.Milliseconds()), "p50_ms")
		b.ReportMetric(float64(p95.Milliseconds()), "p95_ms")
		b.ReportMetric(float64(after.HeapInuse)/(1024*1024), "heap_inuse_MB")
	}
}

func BenchmarkLargeAddressGetSpendUTXOs(b *testing.B) {
	idx, _, spendBytes := setupMegaAddressBenchIndexer(b, 10, benchMegaSpendCount)
	b.Logf("synthetic mega-address spend: %d bytes (%d segs)", spendBytes, benchMegaSpendCount)

	res, err := idx.GetSpendUTXOs(benchMegaAddress)
	if err != nil {
		b.Fatalf("warmup GetSpendUTXOs: %v", err)
	}
	if len(res) != benchMegaSpendCount {
		b.Fatalf("unexpected spend count: got %d want %d", len(res), benchMegaSpendCount)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		out, err := idx.GetSpendUTXOs(benchMegaAddress)
		if err != nil {
			b.Fatalf("GetSpendUTXOs: %v", err)
		}
		if len(out) != benchMegaSpendCount {
			b.Fatalf("unexpected count: %d", len(out))
		}
	}
}
