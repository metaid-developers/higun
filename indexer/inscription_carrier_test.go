package indexer

import (
	"testing"

	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/inscription"
	"github.com/metaid/utxo_indexer/storage"
)

// TestProcessCarriersAndReorgCleanup replays the 2026-10-28 incident reveal
// shape through the confirmed path: a commit carrier inherited by vout0 and a
// new MRC20 carrier on vout1, then verifies the records serve queries and are
// dropped when the block is rolled back.
func TestProcessCarriersAndReorgCleanup(t *testing.T) {
	idx := newBalanceIndexTestIndexer(t)
	config.GlobalConfig.RPC.Chain = "btc"

	carrierStore, err := storage.NewPebbleStore(config.IndexerParams{}, t.TempDir(), storage.StoreTypeCarrier, 1)
	if err != nil {
		t.Fatalf("NewPebbleStore carrier: %v", err)
	}
	t.Cleanup(func() { carrierStore.Close() })
	idx.SetCarrierStore(carrierStore)

	// Inputs of the reveal: a 546-sat commit carrier (already recorded) and a
	// plain 1270-sat funding output.
	if err := idx.utxoStore.Set([]byte("commit-tx"), []byte("addr-a@546@1700@0")); err != nil {
		t.Fatalf("seed commit row: %v", err)
	}
	if err := idx.utxoStore.Set([]byte("funding-tx"), []byte("addr-b@1270@1700@0")); err != nil {
		t.Fatalf("seed funding row: %v", err)
	}
	commitEntry := inscription.Entry{ID: "commit-txi0", Kind: inscription.KindOrdinal, SatOffset: 0}
	if err := carrierStore.Set([]byte("commit-tx:0"), []byte(inscription.EncodeEntries([]inscription.Entry{commitEntry}))); err != nil {
		t.Fatalf("seed commit carrier: %v", err)
	}
	gate := storage.NewBloomGate()
	if err := gate.BuildFrom(carrierStore); err != nil {
		t.Fatalf("build gate: %v", err)
	}
	idx.SetCarrierGate(gate)

	block := &Block{
		Height: 900,
		Transactions: []*Transaction{
			{
				ID: "reveal-tx",
				Inputs: []*Input{
					{TxPoint: "commit-tx:0"},
					{TxPoint: "funding-tx:0"},
				},
				Outputs: []*Output{
					{Address: "addr-a", Amount: "546"},
					{Address: "addr-a", Amount: "546"},
				},
				Reveals: []inscription.Reveal{{InputIndex: 1, Pointer: -1, Kind: inscription.KindMRC20Carrier}},
			},
		},
	}
	idx.processCarriers(block)

	carriers := idx.GetCarrierEntries([]string{"reveal-tx:0", "reveal-tx:1"})
	if got := carriers["reveal-tx:0"]; len(got) != 1 || got[0] != commitEntry {
		t.Errorf("reveal-tx:0 = %+v, want inherited %v", got, commitEntry)
	}
	want := inscription.Entry{ID: "reveal-txi1", Kind: inscription.KindMRC20Carrier, SatOffset: 0}
	if got := carriers["reveal-tx:1"]; len(got) != 1 || got[0] != want {
		t.Errorf("reveal-tx:1 = %+v, want %v", got, want)
	}

	// Query decoration: carrier fields set on the marked UTXO only.
	utxos := []UTXO{
		{TxID: "reveal-tx", Index: "0", Amount: 546},
		{TxID: "reveal-tx", Index: "1", Amount: 546},
		{TxID: "other-tx", Index: "0", Amount: 2000},
	}
	idx.decorateUTXOs(utxos)
	if !utxos[0].IsInscriptionCarrier || len(utxos[0].InscriptionIds) != 1 {
		t.Errorf("utxo0 = %+v, want carrier marked", utxos[0])
	}
	if !utxos[1].IsInscriptionCarrier || utxos[1].InscriptionIds[0] != "reveal-txi1" {
		t.Errorf("utxo1 = %+v, want carrier marked", utxos[1])
	}
	if utxos[2].IsInscriptionCarrier || utxos[2].InscriptionIds != nil {
		t.Errorf("utxo2 = %+v, want unmarked", utxos[2])
	}

	// Rollback drops the carrier records created by the block, but keeps the
	// commit carrier that the block merely spent.
	rollback := &Block{
		Height:   900,
		UtxoData: map[string][]string{"reveal-tx": {"addr-a@546@1700@0", "addr-a@546@1700@1"}},
	}
	if err := idx.DoDelete(rollback); err != nil {
		t.Fatalf("DoDelete: %v", err)
	}
	assertStoreMissing(t, carrierStore, "reveal-tx:0")
	assertStoreMissing(t, carrierStore, "reveal-tx:1")
	if _, err := carrierStore.Get([]byte("commit-tx:0")); err != nil {
		t.Fatalf("commit carrier should survive rollback, got err=%v", err)
	}
}
