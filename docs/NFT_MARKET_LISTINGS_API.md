# NFT Market Listings API

Merged view of all NFT sell listings for an album or a seller, across both settlement kinds:

- `kind: "space"` — classic NftSell listings (proto 65537), `price` in satoshis.
- `kind: "ft"` — FT-priced listings (proto 102, `NftSellForToken`), `price` in raw FT units, with `ftCodeHash` / `ftTokenID` identifying the token.

## GET /nft/market/genesis/listings

Query params: `codeHash` (required), `genesis` (required), `cursor` (default 0), `size` (default 100, max 500).

## GET /nft/market/address/listings

Query params: `address` (required), `codeHash`, `genesis` (optional filters), `cursor`, `size` (same defaults).

## Response item

```json
{
  "kind": "ft",
  "codeHash": "...", "genesis": "...", "tokenIndex": 42,
  "sellerAddress": "1...", "contractAddress": "1...",
  "txid": "...", "txIndex": 0, "value": 1000, "valueString": "1000",
  "height": 850000,             // -1 = still in mempool (0-conf)
  "price": 25000000,            // sats for space / raw FT units for ft
  "ftCodeHash": "c9cc...", "ftTokenID": "2ee1...",  // empty for space
  "isReady": true,              // NFT's current owner == contractAddress
  "sensibleId": "...", "tokenSupply": 0, "metaTxId": "...", "metaOutputIndex": 0,
  "flag": "<txid>_<index>"
}
```

Both kinds are merged (confirmed + mempool, minus spent) and sorted by `tokenIndex`. Pagination uses `cursor`/`nextCursor` like the other NFT endpoints.

Note: mempool rows of the legacy `/nft/*/sell-utxos` endpoints now carry real `price`/`contractAddress` values (previously `0` / empty); confirmed rows are unchanged.

## Deploy notes

- `config_mvc_nft_pro.yaml` **must** contain a top-level `chain: "mvc"` key (in addition to `rpc.chain`). higun main now validates this at startup and exits with `chain mismatch: config.chain=btc but rpc.chain=mvc` if it is missing or wrong. This requirement exists on current `main` independent of the `nft_sell_ft` feature.
- `deploy/Dockerfile.nft` builds with `golang:1.24.0` (go.mod requires Go >= 1.24; the old `golang:1.23.2` image fails at `go mod download`).
- On first boot the runtime creates 4 additional pebble store directories under the data dir: `address_sell_ft_nft_income`, `address_sell_ft_nft_spend`, `codehash_genesis_sell_ft_nft_income`, `codehash_genesis_sell_ft_nft_spend` (plus their mempool counterparts created at runtime). They start empty; no config keys, no migration, no backfill.
