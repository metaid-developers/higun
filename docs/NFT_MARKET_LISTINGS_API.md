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
