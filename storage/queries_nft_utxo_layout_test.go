package storage

import "testing"

// GetByNftUTXO must parse the layout processNftOutputs actually writes:
// CodeHash@Genesis@sensibleId@TokenIndex@Index@Value@TokenSupply@MetaTxId@MetaOutputIndex@timestamp
// The old parser skipped sensibleId, shifting every later field by one
// (tokenIndex got the sensibleId, Index got the tokenIndex), which made
// mempool spends of 0-conf NFT outputs record the wrong output index.
func TestGetByNftUTXOParsesProcessNftOutputsLayout(t *testing.T) {
	db, err := NewSimpleDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewSimpleDB: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("SimpleDB.Close: %v", err)
		}
	})

	// exact layout written by mempool processNftOutputs
	value := "codeHashAA@genesisBB@sensibleIdCC@1531@1@546@100@metaTxIdDD@3@1700000000"
	if err := db.AddRecord("txidAA:1", "addrAA", []byte(value)); err != nil {
		t.Fatalf("AddRecord: %v", err)
	}

	address, codeHash, genesis, sensibleId, tokenIndex, valueOut, tokenSupply, metaTxId, metaOutputIndex, index, err := db.GetByNftUTXO("txidAA:1")
	if err != nil {
		t.Fatalf("GetByNftUTXO: %v", err)
	}
	if address != "addrAA" {
		t.Fatalf("address = %q, want addrAA", address)
	}
	if codeHash != "codeHashAA" {
		t.Fatalf("codeHash = %q", codeHash)
	}
	if genesis != "genesisBB" {
		t.Fatalf("genesis = %q", genesis)
	}
	if sensibleId != "sensibleIdCC" {
		t.Fatalf("sensibleId = %q, want sensibleIdCC", sensibleId)
	}
	if tokenIndex != "1531" {
		t.Fatalf("tokenIndex = %q, want 1531", tokenIndex)
	}
	if index != "1" {
		t.Fatalf("index = %q, want 1", index)
	}
	if valueOut != "546" {
		t.Fatalf("value = %q, want 546", valueOut)
	}
	if tokenSupply != "100" {
		t.Fatalf("tokenSupply = %q, want 100", tokenSupply)
	}
	if metaTxId != "metaTxIdDD" {
		t.Fatalf("metaTxId = %q, want metaTxIdDD", metaTxId)
	}
	if metaOutputIndex != "3" {
		t.Fatalf("metaOutputIndex = %q, want 3", metaOutputIndex)
	}
}
