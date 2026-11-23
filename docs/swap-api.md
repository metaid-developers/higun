# HIGUN MVC Swap 数据层 API（swap-indexer）

> 对应需求：`docs/swap-pool-data-requirements.md`（metaid.market swap 业务服务方提出）
> 实现范围：R1 / R2 / R3 / R4a / R6（P0）。R4b（池子状态解析 + swapId 维度索引）按文档 §5 的备选分工交由 swap 业务服务用 mvcswap-core tslib 自行解析：拿到 `scriptHex` 后用 `tokenSwapProto.ts`/`swapV2Proto.ts` 的 `getSwapInfo` 解析 reserves/feeRate 等状态。
> 适用部署：`chain: mvc` 的 higun 实例。BTC/DOGE 部署上这些端点返回 400。

---

## 0. txid 口径（R6，所有端点统一）

MVC version-10 交易存在两套 txid：**节点口径（node txid，GetNewHash2 形式）** 与 **legacy 口径（钱包侧 wire hash，double-sha256 形式）**。higun 已按链上实测将别名映射固定为 legacy → node（`indexer/tx_alias.go`，2026-11-21 修正）。

**本数据层全部端点统一以 node txid 为准：**

- 请求：输入 txid 允许 legacy 形式。查询采用**降级式别名回退**——先按请求形式查询节点，仅在节点返回 not-found 时按 legacy→node 别名重查一次。绝不把已成功的查询重定向到别名形式（该模式曾在 0342018 修复中确认会清空活查询）。
- 响应：`txid` 字段恒为节点口径；当交易为 version ≥ 10 且两种形式不同时，额外返回 `legacyTxid`（从 raw hex 本地计算）。version < 10 的交易两种形式相同，不返回该字段。
- `/swap/utxos` 与内部索引键一律使用节点口径 txid（区块数据来自节点、mempool 侧经 `GetNewHash` 归一）。

---

## 1. R1 — 交易 SPV 证明

```
GET /mvc/tx/:txid/proof
→ 200 {
  "txid": "<node txid>",          // 证明绑定的口径（节点口径）
  "legacyTxid": "...",             // 仅 version>=10 且与节点口径不同时出现
  "height": 123456,
  "blockHash": "...",
  "blockHeader": "<160 hex>",      // 80 字节区块头 wire 原始序列化
  "merkleBranch": ["<64 hex>", ...], // 自底向上的兄弟哈希（display hex）
  "txIndex": 3,                    // 交易在区块内的序号（决定折叠方向）
  "txHex": "<raw hex>"
}
→ 404 交易不存在或未确认（mempool 交易无证明；0-conf 场景先用 R2 raw tx 构建下一笔，确认后再取 proof 兜底）
→ 502 节点侧 proof 构建失败
```

- 实现：`gettxoutproof [txid, blockhash]` → 按 BTC Core CMerkleBlock 布局解码 partial merkle tree（叶子哈希与 node txid 严格相等绑定；txIndex 由匹配路径位重建）+ `getblockheader`（取 height）。
- **服务端自校验后才返回**：`hash256(blockHeader) == blockHash`、树根 == `header.merkleRoot`、独立分支折叠复现根。任何一项失败返回 502 —— 错误 proof 在下游合约解锁时必然失败，宁可当场报错。
- 消费方验证：`hash256(blockHeader) == 该高度头哈希`；`merkleBranch` 自底向上折叠：第 i 层若 `txIndex >> i & 1 == 1` 则 `parent = hash256(sibling || current)`，否则 `parent = hash256(current || sibling)`；折叠结果 == `blockHeader.merkleRoot`。

## 2. R2 — MVC raw tx 查询

```
GET /mvc/tx/:txid/raw
→ 200 { "txid": "<node txid>", "txHex": "<raw hex>", "legacyTxid": "..." }
→ 404 不存在（含别名解析后仍不存在）
→ 502 节点错误
```

- **mempool 未确认交易可查**（`getrawtransaction` 非冗余模式），0-conf 链式续约时上一笔 swap 未确认也能读完整 hex。

## 3. R3 — MVC 广播

```
POST /mvc/broadcast  { "hex": "<raw tx hex>" }
→ 200 { "txid": "<节点返回的 txid>", "message": "", "legacyTxid": "?" }
→ 200 { "txid": "", "message": "<节点拒绝原因>" }   // 节点校验失败，透传节点错误
→ 400 { "txid": "", "message": "request parameter error: hex is required" }
→ 503 blockchain client 未配置
```

- 成功时的 `txid` 是**节点响应返回的 txid**（节点口径），非本地计算。
- 独立端点，不复用 BTC 专用的 `/btc/broadcast`（请求字段 `hex` vs `rawTx`、响应契约不同）。

## 4. R4a — 白名单合约 UTXO 索引

### 4.1 配置（config.yaml）

```yaml
# MVC swap 数据层白名单索引（任一命中即入库）
swap_index_enabled: true
swap_script_hashes:        # 完整锁定脚本 sha256 的 hex 列表（64 hex/项），精确匹配
  - "<sha256(script) hex>"
swap_codehashes:           # 脚本代码前缀 hash160 的 hex 列表（40 hex/项），同一合约不同实例共用
  - "<hash160(code) hex>"
swap_code_tail_len: 207    # swap 合约的 DATA_LEN（字节）；代码前缀 = script[:len-DATA_LEN]（示例已勘误：207=swap池，147=token）
```

- **codehash 口径**（与 mvcswap-core `tslib/tokenSwapProto.ts` 的 `getScriptCodeHash` 完全同构，已对照本地仓库源码核实）：MetaContract 布局中可变状态位于距脚本**尾部**定长偏移的数据段内，故 `code = script[:len-DATA_LEN]`、`codeHash = hash160(code)`（ripemd160(sha256)）。`swap_code_tail_len` 即 mvcswap-core tslib proto 里的 `DATA_OFFSET`（`getDataLen()`，单位字节）。**已知值：tokenSwapProto（V2 swap，MVP 布局）= 207；swapV2Proto（range 池）= 384**；自研合约实例按其 proto 常量配置。**配置 swap_codehashes 时必填**，缺省则 codehash 分支禁用并告警（错误尾长会匹配到错误实例，宁可不用）。参考：token-core 的 FT proto 是另一套布局（DATA_LEN=147），两者不可混用。
- 两种白名单任一命中即索引；索引主键一律为 `sha256(完整锁定脚本)`（scripthash），codehash 命中允许同一合约的不同实例共享查询面。
- **配置在进程启动时加载**：修改白名单需重启生效。白名单新增前已索引的历史区块不会回溯入库——如需历史数据，从池子 genesis 交易所在高度起用 `/blocks/reindex?start=<H>&end=<H>`（配合 `admin_token`）按区间重放到当前高度，或 `?reset=true` 全量重置重建；白名单变更后未重放区间的池子历史 UTXO 不可查（新块照常入库）。
- 未配置（`swap_index_enabled` 缺省 false 或白名单全空）时零开销：匹配器不安装、swap 存储不打开、`/swap/utxos` 返回 400 `swap index disabled`。

### 4.2 存储布局

独立 Pebble store（`data/swap/`，分片同其他 store）：

| 键 | 值 | 说明 |
|---|---|---|
| `p:<txid>:<vout>` | `<scripthash>@<amount>@<height>` | outpoint 元数据；路由花费归属 + txid 模式查询 |
| `i:<scripthash>` | `,<point>@<amount>@<height>@<scriptHex>,...` | income 账本（merge 幂等，reindex 安全） |
| `s:<scripthash>` | `,<point>@<spendTxid>@<height>,...` | spend 账本 |

mempool 侧（SimpleDB，随 `/mempool/rebuild` 重建、随驱逐对账清扫）：`mempool_swap_income`（`<scripthash>_<point>_<unixtime>` → `<amount>@<scriptHex>`）、`mempool_swap_spend`（`<scripthash>_<prevPoint>_<unixtime>` → spendingTxid）、`mempool_swap_point`（`<point>` → scripthash 反查表 + `alias:<legacyTxid>` → nodeTxid 别名，供 version-10 父交易被 legacy 口径引用时解析）。

### 4.3 查询

```
GET /swap/utxos?scripthash=<sha256hex>&spent=false&includeMempool=1
GET /swap/utxos?scripthash=<sha256hex>&txid=<txid>        // 某笔池子交易产出的新池 UTXO（mempool 亦返回）
GET /swap/utxos?txid=<txid>&includeMempool=1              // 不带 scripthash 时自动从 point 反查表解析
→ 200 [
  {
    "txid": "<node txid>",     // 节点口径（R6）
    "vout": 0,
    "satoshis": 6666666,
    "scriptHex": "...",        // 完整锁定脚本 hex（swap 服务自行用 tslib 解析池子状态）
    "height": 880001,          // 确认行才有；mempool 行无此字段
    "mempool": true,           // 仅 mempool 行
    "spentBy": null            // 未花费为 null；已花费为花费交易 txid（confirmed 与 mempool 两级都覆盖）
  }, ...
]
→ 400 参数错误 / swap index disabled
```

- `spent=false`（默认）：只返回**当前可花费**的 UTXO——在 confirmed 与 mempool 任一级已有花费记录的行不返回（0-conf 语义下 mempool 花费即视为消耗）。
- `spent=true`：返回全部行，`spentBy` 携带花费交易 txid（confirmed 花费优先；并发 mempool 双花取最新时间戳者）。用它可以查看完整链式续约链：A(mempool) 花掉池 UTXO-1 产出 UTXO-2、B(mempool) 再花 UTXO-2，三条 UTXO 的 `spentBy` 链可见。
- `includeMempool=1`：合并 mempool 账本视图。确认行若被 mempool 交易花费，`spentBy` 为该未确认交易 txid。
- 延迟：确认侧随块处理入库；mempool 侧走 ZMQ rawtx 链路（与现有 mempool 账本同延迟量级）。

### 4.4 一致性保障

- **reorg**：回滚按块重建（`DeleteDataByBlockHeight` 链上路径），swap 的 point/income/spend 行随块精确回退；备用归档路径不含 swap 行（swap 行不进归档文件），该路径回滚后如出现陈旧 swap 行，reindex 清理。
- **节点驱逐**：`ReconcileStaleEntries`（10 分钟周期）同步清扫 swap mempool 账本——驱逐的花费交易的花费记录删除后，池 UTXO 恢复"可花费"呈现。
- **确认迁移**：输出确认时删 mempool income/point 行，输入确认时删 mempool spend 行（与地址账本同一清理时机）。
- **version-10**：mempool 父交易入库时同时记录节点口径 point 行与 legacy→node 别名行；子交易无论以哪种口径引用父交易都能解析到 scripthash（别名行在父交易确认后被 confirmed 清理覆盖，残留行无害——legacy 口径与交易字节一一对应，不存在误绑定）。

---

## 5. 与需求文档的对应关系

| 需求 | 状态 | 位置 |
|---|---|---|
| R1 SPV proof | ✅ | `blockchain/merkle.go` + `blockchain/client_mvc_proof.go` + `GET /mvc/tx/:txid/proof` |
| R2 raw tx | ✅ | `blockchain/client_mvc_tx.go` + `GET /mvc/tx/:txid/raw` |
| R3 broadcast | ✅ | `POST /mvc/broadcast`（复用 `SendRawTransaction`，返回节点 txid） |
| R4a 白名单索引 | ✅ | `indexer/swap_matcher.go` + `indexer/swap_index.go` + `mempool/swap.go` + `GET /swap/utxos` |
| R4b 池子状态解析 | ➜ 交由 swap 服务（文档 §5 认可的分工），scriptHex 已随 R4a 返回 | — |
| R6 txid 口径 | ✅ | 见 §0；全部端点节点口径 + legacyTxid 并返回 |

## 6. 验收对照（需求 §7）

1. R1 proof + R2 raw → TxOutputProof：proof 结构按契约字段返回，服务端已做三重自校验；配合请求方的 `TxUtil.verifyTxOutput` 验证脚本联调。
2. 确认交易 ≤1 块内 R1/R2 可查（随块处理）；mempool R2 即时（节点 RPC 直查）、R4 链式视图 ≤2s（ZMQ rawtx 现有链路）。
3. R4：白名单配置后可列出全部未花 UTXO，花费追踪/mempool 链见 §4.3。
4. R6：见 §0。

## 7. 已知边界

- 白名单新增后的历史块不自动回溯（见 §4.1），联调前请先配好白名单或安排 reindex。
- 归档回退路径的 reorg 回滚不含 swap 行清理（§4.4）。
- 未实现 R4b：池子 reserves/feeRate 解析、`GET /swap/pool/:swapId/utxo` 不在本期范围；scriptHex 已返回，swap 服务用 mvcswap-core tslib 解析。
- `gettxoutproof` 依赖节点的 merkle 证明能力（MVC 节点兼容 BTC RPC 族）；若目标节点禁用该 RPC，R1 返回 502。


---

## 附：需求文档终审（metaid.market，2026-11-24，主网验证收官后）

mvcswap-core 主网验证弧线已完整闭合（genesis→建池→addLiquidity→swap 全部上链），据此复审本需求与实现：

| 需求 | 终审结论 |
|---|---|
| R1 merkle proof | **对 swap 解锁非必需**（sCrypt TxOutputProof 用 112B 扩展 txid 结构，从 raw tx 本地计算，无需区块头/merkle 分支）。实现无害，保留为可选能力，不阻塞合并 |
| R2 raw tx（含 mempool）| ✅ 必需且正确 —— 我们整个验证弧线依赖同语义（0-conf 链式广播） |
| R3 broadcast | ✅ 必需且正确（返回节点 txid） |
| R4a 白名单索引 | ✅ P0 修复正确（`code=script[:len-DATA_LEN]`+配置化尾长）。**已用主网真实池子脚本对拍通过**（TestSwapCodehashMainnetVector，脚本=tx 111e063a out0，codehash=84c4452c…，尾长 207；且该 codehash 经证明跨池状态不变） |
| R4b 池状态解析 | 维持由 swap 服务用 tslib 解析（我们已验证 getSwapInfo 可直接读主网池子储备） |
| R6 txid 口径 | 防御性正确（我们实测 patched lib 的 v10 txid==节点 txid，别名路径不会触发，但保留无害） |

**运维勘误**：本文档前文示例 `swap_code_tail_len: 147` 是 token 布局的值，**swap 池应配 207**（tokenSwapProto）。注意 codehash 白名单按合约族一种尾长配置；op 实例（MvcToToken/AddLiquidity/FetchToken）等其它合约请用 `swap_script_hashes`（sha256 全脚本）分支，天然免疫布局差异。

**真池联调值（可直接用）**：`swap_codehashes: [84c4452c13885d1538977e500e47f767910c668c]`、`swap_code_tail_len: 207` —— 配置后 /swap/utxos 应能在确认后列出 tx 111e063a out0（当前池 UTXO，satoshis≈220,300−projFee）。

**结论：修复符合最新情况，可合并**（--no-ff 进 main 前建议跑一次全量 go test，本次 indexer/mempool/api 三包全绿）。
