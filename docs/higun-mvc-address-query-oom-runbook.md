# Higun MVC Address Query OOM Mitigation Runbook (P0 R1-R5, P1 R6-R8, R11)

This runbook documents the configuration, observability, verification, sibling-endpoint audit (R11), and rollback procedures for the MVC mega-address query OOM fixes implemented on branch `fix/mvc-address-query-oom` (baseline `c151f09`).

All newly introduced options default to disabled (`false` / `0`), so an unchanged `config.yaml` preserves exact prior runtime behavior. No Pebble merger name (`pebble.concatenate`), storage layout, or HTTP JSON response schema was changed.

---

## 1. Benchmark Summary (Baseline `c151f09` vs. Post-Fix)

Measured on Apple M1 Pro (`GOTOOLCHAIN=go1.24.0`, Go 1.24.0) with a synthetic mega-address matching `.128` scale (`446,870` income segments / `37.54 MB` + `337,214` spend segments / `48.22 MB`, `109,656` live UTXOs):

| Benchmark | Baseline `B/op` | Post-Fix `B/op` | Memory Reduction | Baseline `allocs/op` | Post-Fix `allocs/op` | Notes |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| `BenchmarkLargeAddressGetUTXOs-8` | 479.1 MB | **81.3 MB** | **-83.0% (5.89x)** | 1,345,892 | **109,685** | 109,656 live UTXO txid strings + 29 parser allocs |
| `BenchmarkLargeAddressGetBalance-8` | 359.9 MB | **62.9 MB** | **-82.5% (5.72x)** | 1,238,045 | **29** | 42,691x fewer allocs; zero GC-scanned map pointers |
| `BenchmarkLargeAddressGetSpendUTXOs-8` | 130.2 MB | **53.6 MB** | **-58.8% (2.43x)** | 100 | **8** | Zero-copy Pebble view + single backing string |
| `BenchmarkDedupMergerFinishLargeRow-8` | 198.0 MB | **65.1 MB** | **-67.1% (3.04x)** | 2,108 | **5** | Latency 59.7 ms -> **31.9 ms** (1.87x faster) |

Concurrency load test (`TestServerFiftyConcurrentMegaAddressQueriesCoalesceAndProtectLightQueries`, `-race`):
- 50 concurrent `/utxos` + 50 concurrent `/balance` on a multi-MB address + 10 concurrent light queries:
  - Heavy store acquisitions: **2** (1 for all 50 `/utxos`, 1 for all 50 `/balance`)
  - Coalesced/cache hits: **107**
  - Light address max latency during storm: **4.74 ms**

---

## 2. Recommended Production Configuration (`.128` / 10 GiB Container)

Add or update the following sections in `/home/mvc-utxo-indexer/config.yaml` (staged rollout recommended: enable `diagnostics` + `api_server` first, then `address_query`, then `utxo_validation_*`, then `memory_budget.use_cgroup_for_go_limit`):

```yaml
# R1-R2: Request coalescing, short-TTL result cache, and heavy-row concurrency limiter
address_query:
  singleflight_enabled: true
  cache_ttl_ms: 2000                  # 2s TTL; immediately invalidated on mempool/block/reorg writes
  cache_max_entries: 1024
  cache_max_bytes: 134217728          # 128 MiB hard cap across all cached responses
  heavy_row_threshold_bytes: 4194304  # 4 MiB combined income+spend row threshold
  heavy_max_concurrency: 2            # max concurrent heavy-address recomputations
  heavy_max_wait_ms: 2000             # return 429 + Retry-After if queue waits > 2s
  retry_after_seconds: 2

# R4: gettxout validation cache, per-request budget cap, and JSON-RPC batching
utxo_validation_enabled: true
utxo_validation_concurrency: 8
utxo_validation_rpc_timeout_seconds: 5
utxo_validation_cache_enabled: true
utxo_validation_cache_max_entries: 200000
utxo_validation_cache_unspent_ttl_ms: 60000    # 60s fallback TTL (event-invalidated on spend)
utxo_validation_cache_spent_ttl_ms: 3600000    # 1h terminal spent cache (cleared on reorg)
utxo_validation_max_per_request: 1000          # cap uncached RPCs/req; sets X-UTXO-Validation-Truncated
utxo_validation_rpc_batch_size: 50             # batch 50 gettxout calls per HTTP POST (preserves alias fallback)

# R5 + R8: HTTP timeouts, graceful shutdown before Pebble close, structured access log
api_server:
  read_header_timeout_seconds: 5
  read_timeout_seconds: 15
  write_timeout_seconds: 60
  idle_timeout_seconds: 60
  shutdown_timeout_seconds: 15
  access_log_enabled: true
  access_log_hash_address: false      # set true if addresses should be sha256-hashed in logs

# R7: Decouple GOMEMLIMIT from small memory_gb (which bounds Pebble cache/memtables)
memory_gb: 2
memory_budget:
  use_cgroup_limit: true
  use_cgroup_for_go_limit: true       # sizes GOMEMLIMIT from 10 GiB cgroup -> 6.5 GiB instead of 1.3 GiB
  go_memory_limit_percent: 65         # 6.5 GiB in a 10 GiB container (leaves 3.5 GiB for Pebble + OS)
  gogc: 50                            # more frequent GC cycles for lower peak heap under bursts
  pebble_cache_percent: 12
  pebble_memtable_percent: 8
  reserve_percent: 15
  main_store_count: 5

# R8: Loopback-only diagnostics server (pprof + expvar + /debug/query-stats)
diagnostics:
  enabled: true
  bind: "127.0.0.1:6060"
  pprof_enabled: true
  expvar_enabled: true
  sample_interval_seconds: 30
  profile_dir: "/data/diagnostics"
  high_water_profile_percents: [75, 85]
  memory_log_every_n_blocks: 100
  memory_checkpoint_min_percent: 60
```

---

## 3. R11 Sibling Endpoint Evaluation Matrix

| Endpoint | Underlying Store(s) | Mega-Address Growth Risk | Protections Applied |
| --- | --- | --- | --- |
| `GET /utxos` | `income` + `spend` + mempool + `gettxout` | **Critical** (multi-10MB rows + RPC storm) | R1 (singleflight + TTL cache + invalidation), R2 (heavy limiter), R3 (ctx cancel), R4 (validation cache + cap + batch RPC), R6 (`ViewWithShard` + `flatCompactSet`) |
| `GET /balance` | `balanceStore` or `income` + `spend` + mempool | **Critical** when balance index not ready | R1 (singleflight + TTL cache keyed by `dustThreshold`), R2 (heavy limiter), R3 (ctx cancel), R6 (`ViewWithShard` + `flatCompactSet`, 29 allocs/op) |
| `GET /utxos/history` | `income` + `spend` + mempool | **High** (scans both full rows before paging) | R1 (singleflight + TTL cache on full tx list), R2 (heavy limiter), R3 (ctx cancel), R6 (`ViewWithShard` + `outpointUint64Map`) |
| `GET /utxos/spend` | `spend` | **High** (48MB+ single row) | R1 (singleflight coalescing; oversized rows auto-skip cache), R2 (`ReadIfUnderLimit` heavy limiter), R3 (ctx cancel), R6 (`ViewWithShard` + single backing string) |
| `GET /mempool/utxos` | `mempool_income` prefix | **Low** (bounded by active unconfirmed mempool only; pruned every block + 10m reconciler) | No heavy-row risk; unchanged |
| `GET /utxo/db?tx=...` | `utxoStore` point get | **Low** (single tx key, typically < 10 KB; does not grow with address history) | No heavy-row risk; unchanged |

---

## 4. Observability & Verification Checklist

After deployment (or in local/staging tests), check:

1. **Startup logs**:
   - Confirm `[MemoryBudget] Applied Go memory limit: ... chosen=6979321856 ...` (~6.5 GiB in a 10 GiB container) and `[MemoryBudget] Applied GOGC: previous=100 chosen=50`.
   - Confirm no startup errors on `diagnostics` bind (`127.0.0.1:6060`).
2. **Query guard & validation metrics**:
   ```bash
   curl -s http://127.0.0.1:6060/debug/query-stats | jq .
   curl -s http://127.0.0.1:6060/debug/memory | jq .
   curl -s http://127.0.0.1:6060/debug/vars | jq .higun_query_stats
   ```
   Key fields to watch:
   - `address_query.heavy_in_flight`, `heavy_waiting`, `heavy_rejected_total`
   - `address_query.coalesced_hits_total`, `cache_hits_total`, `cache_hit_ratio`, `cache_bytes`
   - `utxo_validation.cache_hits_total`, `rpc_calls_total`, `skipped_total`
3. **Structured access logs**:
   - Lines prefixed with `[AccessLog] {"ts":...,"route":"/utxos","status":200,"duration_ms":...,"in_flight":...,"row_bytes":...,"result_count":...,"heavy":true,"cache_hit":...,"coalesced":...}`.
4. **Validation truncation headers**:
   - When a mega-address exceeds `utxo_validation_max_per_request` uncached UTXOs, `/utxos` returns HTTP 200 with:
     - `X-UTXO-Validation-Truncated: true`
     - `X-UTXO-Validation-Checked: <N>`
     - `X-UTXO-Validation-Skipped: <M>`
   - Subsequent requests reuse cached verdicts without consuming budget until all UTXOs are validated.
5. **Graceful shutdown**:
   - Send `SIGTERM` (`docker stop`): logs should show `HTTP server drained cleanly` before `Close utxoStore` / `Close addressStore`, with zero `panic: pebble: closed`.

---

## 5. One-Click Rollback

Every new runtime behavior is config-gated and leaves Pebble storage untouched:

- **Disable individual features without image rollback**: set the relevant flags back to `false` / `0` in `config.yaml` and restart the container:
  - `address_query.singleflight_enabled: false`, `cache_ttl_ms: 0`, `heavy_row_threshold_bytes: 0`, `heavy_max_concurrency: 0`
  - `utxo_validation_cache_enabled: false`, `utxo_validation_max_per_request: 0`, `utxo_validation_rpc_batch_size: 0`
  - `memory_budget.use_cgroup_for_go_limit: false`, `gogc: 0`
  - `api_server.access_log_enabled: false`
- **Full binary rollback**: revert to the previous container image tag built from `c151f09`. All Pebble databases (`income`, `spend`, `utxo`, `meta`, `mempool_*`) are 100% backward-compatible.
