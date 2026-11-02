package indexer

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
)

// backfillFakeClient serves prepared blocks and logs which heights were
// fetched; an optional gate pauses GetBlock to test single-flight behavior.
type backfillFakeClient struct {
	blocks   map[int64]*Block
	fetchLog []int64
	gate     chan struct{}
}

func (f *backfillFakeClient) GetBlock(height int64) (*Block, error) {
	if f.gate != nil {
		<-f.gate
	}
	f.fetchLog = append(f.fetchLog, height)
	block, ok := f.blocks[height]
	if !ok {
		return nil, fmt.Errorf("block %d not found", height)
	}
	return block, nil
}

func newCarrierBackfillTestIndexer(t *testing.T) *UTXOIndexer {
	t.Helper()
	oldPause := carrierBackfillPause
	oldMemPercent := carrierBackfillMemPercent
	carrierBackfillPause = 0
	carrierBackfillMemPercent = func() float64 { return 0 }
	t.Cleanup(func() {
		carrierBackfillPause = oldPause
		carrierBackfillMemPercent = oldMemPercent
	})
	idx := newBalanceIndexTestIndexer(t)
	config.GlobalConfig.RPC.Chain = "btc"

	carrierStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore carrier: %v", err)
	}
	t.Cleanup(func() { carrierStore.Close() })
	idx.SetCarrierStore(carrierStore)
	return idx
}

func setLastIndexedHeight(t *testing.T, idx *UTXOIndexer, height int64) {
	t.Helper()
	if err := idx.metaStore.Set([]byte("last_indexed_height"), []byte(strconv.FormatInt(height, 10))); err != nil {
		t.Fatalf("set last_indexed_height: %v", err)
	}
}

func waitForBackfillDone(t *testing.T, idx *UTXOIndexer) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if running, _, _ := idx.CarrierBackfillStatus(); !running {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("backfill did not finish within 3s")
}

// twoBlockRevealHistory builds the incident reveal shape: block 900 creates
// carriers (commit carrier inherited on vout0, new MRC20 carrier on vout1),
// block 901 spends vout1 and moves the carrier onto its own output.
func twoBlockRevealHistory(t *testing.T, idx *UTXOIndexer) map[int64]*Block {
	t.Helper()
	// Inputs of the reveal: a 546-sat commit carrier and a plain funding output.
	if err := idx.utxoStore.Set([]byte("commit-tx"), []byte("addr-a@546@1700@0")); err != nil {
		t.Fatalf("seed commit row: %v", err)
	}
	if err := idx.utxoStore.Set([]byte("funding-tx"), []byte("addr-b@1270@1700@0")); err != nil {
		t.Fatalf("seed funding row: %v", err)
	}
	// The reveal output becomes block 901's input; its amount must resolve.
	if err := idx.utxoStore.Set([]byte("reveal-tx"), []byte("addr-a@546@1700@0,addr-a@546@1700@1")); err != nil {
		t.Fatalf("seed reveal row: %v", err)
	}

	commitEntry := inscription.Entry{ID: "commit-txi0", Kind: inscription.KindOrdinal, SatOffset: 0}
	if err := idx.carrierStore.Set([]byte("commit-tx:0"), []byte(inscription.EncodeEntries([]inscription.Entry{commitEntry}))); err != nil {
		t.Fatalf("seed commit carrier: %v", err)
	}

	blocks := map[int64]*Block{
		900: {
			Height: 900,
			Transactions: []*Transaction{{
				ID:      "reveal-tx",
				Inputs:  []*Input{{TxPoint: "commit-tx:0"}, {TxPoint: "funding-tx:0"}},
				Outputs: []*Output{{Address: "addr-a", Amount: "546"}, {Address: "addr-a", Amount: "546"}},
				Reveals: []inscription.Reveal{{InputIndex: 1, Pointer: -1, Kind: inscription.KindMRC20Carrier}},
			}},
		},
		901: {
			Height: 901,
			Transactions: []*Transaction{{
				ID:      "spend-tx",
				Inputs:  []*Input{{TxPoint: "reveal-tx:1"}},
				Outputs: []*Output{{Address: "addr-c", Amount: "546"}},
			}},
		},
	}
	return blocks
}

func TestCarrierBackfillWalksAndInherits(t *testing.T) {
	idx := newCarrierBackfillTestIndexer(t)
	setLastIndexedHeight(t, idx, 901)
	client := &backfillFakeClient{blocks: twoBlockRevealHistory(t, idx)}
	idx.SetBlockchainClient(client)

	started, err := idx.StartCarrierBackfill(900)
	if err != nil || !started {
		t.Fatalf("StartCarrierBackfill = %v, %v", started, err)
	}
	waitForBackfillDone(t, idx)

	if got := client.fetchLog; len(got) != 2 || got[0] != 900 || got[1] != 901 {
		t.Fatalf("fetchLog = %v, want [900 901]", got)
	}
	carriers := idx.GetCarrierEntries([]string{"reveal-tx:0", "reveal-tx:1", "spend-tx:0"})
	want := inscription.Entry{ID: "reveal-txi1", Kind: inscription.KindMRC20Carrier, SatOffset: 0}
	if got := carriers["reveal-tx:1"]; len(got) != 1 || got[0] != want {
		t.Errorf("reveal-tx:1 = %+v, want %v", got, want)
	}
	if got := carriers["spend-tx:0"]; len(got) != 1 || got[0] != want {
		t.Errorf("spend-tx:0 = %+v, want inherited %v", got, want)
	}
	if got := carriers["reveal-tx:0"]; len(got) != 1 || got[0].ID != "commit-txi0" {
		t.Errorf("reveal-tx:0 = %+v, want inherited commit carrier", got)
	}
	if running, progress, _ := idx.CarrierBackfillStatus(); running || progress != 901 {
		t.Errorf("status = running=%v progress=%d, want done at 901", running, progress)
	}
}

func TestCarrierBackfillResumesFromProgress(t *testing.T) {
	idx := newCarrierBackfillTestIndexer(t)
	setLastIndexedHeight(t, idx, 901)
	client := &backfillFakeClient{blocks: twoBlockRevealHistory(t, idx)}
	idx.SetBlockchainClient(client)
	// Simulate an interrupted run that already covered block 900.
	if err := idx.saveBackfillProgress(900); err != nil {
		t.Fatalf("seed progress: %v", err)
	}

	started, err := idx.StartCarrierBackfill(800) // ignored: resume wins
	if err != nil || !started {
		t.Fatalf("StartCarrierBackfill = %v, %v", started, err)
	}
	waitForBackfillDone(t, idx)

	if got := client.fetchLog; len(got) != 1 || got[0] != 901 {
		t.Fatalf("fetchLog = %v, want resume at [901]", got)
	}
}

func TestCarrierBackfillSingleFlight(t *testing.T) {
	idx := newCarrierBackfillTestIndexer(t)
	setLastIndexedHeight(t, idx, 900)
	gate := make(chan struct{})
	blocks := twoBlockRevealHistory(t, idx)
	client := &backfillFakeClient{blocks: blocks, gate: gate}
	idx.SetBlockchainClient(client)

	started, err := idx.StartCarrierBackfill(900)
	if err != nil || !started {
		t.Fatalf("StartCarrierBackfill = %v, %v", started, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if running, _, _ := idx.CarrierBackfillStatus(); running {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	again, err := idx.StartCarrierBackfill(900)
	if err != nil {
		t.Fatalf("second StartCarrierBackfill error: %v", err)
	}
	if again {
		t.Fatal("second start should be refused while running")
	}
	close(gate)
	waitForBackfillDone(t, idx)
}

func TestCarrierBackfillResetClearsProgress(t *testing.T) {
	idx := newCarrierBackfillTestIndexer(t)
	if err := idx.saveBackfillProgress(900); err != nil {
		t.Fatalf("seed progress: %v", err)
	}
	if err := idx.ResetCarrierBackfill(); err != nil {
		t.Fatalf("ResetCarrierBackfill: %v", err)
	}
	if _, ok := idx.loadBackfillProgress(); ok {
		t.Fatal("progress should be cleared")
	}
}

func TestCarrierBackfillSelfPausesOnMemoryPressure(t *testing.T) {
	idx := newCarrierBackfillTestIndexer(t)
	setLastIndexedHeight(t, idx, 900)
	client := &backfillFakeClient{blocks: twoBlockRevealHistory(t, idx)}
	idx.SetBlockchainClient(client)

	oldMemPercent := carrierBackfillMemPercent
	carrierBackfillMemPercent = func() float64 { return 90 }
	t.Cleanup(func() { carrierBackfillMemPercent = oldMemPercent })

	started, err := idx.StartCarrierBackfill(900)
	if err != nil || !started {
		t.Fatalf("StartCarrierBackfill = %v, %v", started, err)
	}
	waitForBackfillDone(t, idx)

	// The gate fires at h=900 (10-block cadence) AFTER processing that block:
	// block 900's records exist, block 901's do not, and the walk stopped.
	carriers := idx.GetCarrierEntries([]string{"reveal-tx:1", "spend-tx:0"})
	if len(carriers["reveal-tx:1"]) == 0 {
		t.Fatal("block 900 was before the gate check and should have records")
	}
	if len(carriers["spend-tx:0"]) != 0 {
		t.Fatal("block 901 must not be processed after the memory self-pause")
	}
	if running, progress, _ := idx.CarrierBackfillStatus(); running {
		t.Fatalf("walk should not be running; progress=%d", progress)
	}
}
