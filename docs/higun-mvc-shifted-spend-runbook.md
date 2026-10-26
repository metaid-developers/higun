# higun MVC 错归属花费（shifted spend）事故 runbook

- 日期：2026-10-20
- 影响链：assist-base-service 补贴池补货依赖 higun `/utxos`；三个充值池地址 `/balance` 与 `/utxos` 数值分裂
- 修复提交：9cff490（代码）、a910fd4（修复 CLI）
- 上游结论先行：**`/balance` 是错的一侧，`/utxos` 是对的一侧**。1LFYPB 真实未花仅 1 个 UTXO / 175,808 sat（节点 gettxout 验证），`/balance` 报的 19 个 / 11,068,196,528 sat 中 18 个是幻影。

## 根因（两层）

1. **utxoStore 行被 mempool 写入污染**：`mempool.processOutputs` 曾对 ZMQ 看到的交易直接 `Set` 主键行（`txid`），内容为 3 字段条目（`address@amount@time`，无 vout）。与确认索引器 Merge 写入的 4 字段条目（`address@amount@time@vout`）混在同一行，形成 `[部分 3 字段前缀][完整 4 字段]` 错位行；个别行（如 921d0141）被 Set 整体覆盖只剩 2 条。触发条件未完全定位（ZMQ 重复投递/部分行写），修复后该路径写 `mem:` 前缀键，不再可能发生。
2. **按位置取地址**：`processSpend` 经 `QueryUTXOAddresses/QueryUTXODetails` 解析输入归属时按「第 N 个逗号段」取地址。错位行上 vout≥2 的解析整体偏移：gas 池 1M1AY 的 `:1` 花费被记到 1LFYPB（10 条），1LFYPB 拆分找零 `:2000` 的真实花费（17 条）被记到 1M1AY，另有 `88c9e085:950` 的花费因当时行只剩 2 条而**被丢弃**（spender=f9509728，blocktime 1780901841，已用 fix_single_spend 补录）。

后果：1LFYPB 的 spend 行缺 18 条真实花费 → income−spend=19 幻影未花 → BalanceIndex 一致地错 → `/balance` 虚高 11,068,196,528 sat。`/utxos` 因 2026-05 引入的节点 gettxout 校验器（`UTXOValidationEnabled`）把幻影过滤掉反而返回了真值 count=1。这也解释了 2026-09-02 事故后「/balance 与 /utxos 求和一致」验收为何在本次失效：两路数据本身都源自同一组被污染的 store，只是 /utxos 多了一层链上校验。

## 代码修复（9cff490）

- 存储层解析按显式 vout 字段匹配；纯无 vout 行（纯 mempool 行）才按位置兜底（`storage.resolveUtxoRowEntry`，导出 `storage.ExtractAddressFromUtxoRow`）。
- mempool 写行改 `mem:` 前缀键，`GetUtxoAddress` 主键 miss 后回退查 `mem:`。
- `indexIncome` 写 utxoStore 由 Merge 改为整行 Set（`BulkSetMapConcurrent`），行是完整快照，重放幂等，重处理可自愈污染行。
- `/utxo/check` 端点同一解析器。

## 数据修复（a910fd4 工具）

前置：先部署新二进制（防新增脏数据），再修数据。已在 /mnt2/sandbox（生产分片拷贝）完整演练通过：三地址 store 未花集与节点 gettxout 逐一相等。

```bash
# 1) 停容器（工具直接打开 Pebble 目录，需独占文件锁）；顺便换上新二进制
sudo docker stop higun_new
cp -p /mvc/higun_mvc/utxo_indexer /mvc/higun_mvc/utxo_indexer.bak.20261020
mv /mvc/higun_mvc/utxo_indexer.new /mvc/higun_mvc/utxo_indexer

# 2) 迁移 vout 可解析的错归属记录（演练结果：22 条）+ 清理混合污染行 + 清 tracked 余额行
/tmp/repair_shifted_spends -data-dir /mnt2/higun_from_8_217/data -shards 4 -apply -clear-balance \
  -addresses 1LFYPB16N2h1Xrbdqjbz285ANqHWcWsLRu,1M1AYMf9GqrNGjzJpCqNDP2hvj6ywPsw1G,1Md4GKJ1KGhQs79jcTEqwLtjWoXmphbSXf,18HscT1cqwhjzyD95TjXtphzj2sQJAv1bv

# 3) 迁移「纯行」上无法自动解析的记录（32 条，逐条经节点 getrawtransaction 核实真主后离线生成）
/tmp/repair_shifted_spends -data-dir /mnt2/higun_from_8_217/data -shards 4 -apply -clear-balance \
  -moves-file /mnt2/sandbox/moves.csv \
  -addresses 1LFYPB16N2h1Xrbdqjbz285ANqHWcWsLRu,1M1AYMf9GqrNGjzJpCqNDP2hvj6ywPsw1G,1Md4GKJ1KGhQs79jcTEqwLtjWoXmphbSXf,18HscT1cqwhjzyD95TjXtphzj2sQJAv1bv

# 4) 补录当年因 unresolved 被丢弃的两条花费记录（花费者均已在节点上验证）
/tmp/fix_single_spend -data-dir /mnt2/higun_from_8_217/data -shards 4 \
  -address 1LFYPB16N2h1Xrbdqjbz285ANqHWcWsLRu \
  -record 88c9e08537dbee0a0c124a19ba1f78f722d73d3120f73ecb9bc1fb1d48bb1536:950@1780901841@f9509728f167d2c65c82afba3254c91fdf7b5ca72c8644a33ea0b22a5d5a3a37
/tmp/fix_single_spend -data-dir /mnt2/higun_from_8_217/data -shards 4 \
  -address 18HscT1cqwhjzyD95TjXtphzj2sQJAv1bv \
  -record 96784892d608d53bbaf8efde1ab079581969069efa52e0af891cbe9208573536:2000@1784312966@8b3e3e6e925ac620b83f85fe87e8a4c6ea7666dff89c6f0100d85af305bc57fe

# 5) 起容器并验收
sudo docker start higun_new
```

补充说明：

- 1Md4GK 的 5 个 20M chunk 未做补录：它们被一笔仍在节点 mempool 中的交易 9a4c6311… 消费（gettxout 含 mempool 视图为 null）。确认前它们仍是合法的 confirmed 未花；/balance(5) 与 /utxos(1，含 mempool 视角) 并行正确。交易上链后 /utxos 稳定为 1。
- 工具对「纯 mempool 行」（无 vout 字段，确认内容已被历史覆盖写破坏）一律不解析、不迁移，只报告；这类行的最终修复需要 /blocks/reindex 级别的重建，不影响本验收。

## 验收

- `GET /balance?address=1LFYPB…` 的 confirmed_utxo_count / confirmed_balance_satoshi 与 `GET /utxos` 条数、求和一致，且等于节点真值（gettxout 可见的未花集）：1LFYPB = 1 / 175,808。
- 同样核对 1M1AY、1Md4GK、18HscT。
- 回归：13ZLeYbqc4MT9HZGQRiamf93cNANZwR2Ec 的 `/utxos` 与 `/balance` 总额保持修复前观测值；`sudo docker logs --since 10m higun_new 2>&1 | grep -c panic:` 为 0。
- 抽查 `/utxo/db?tx=9d7ef0d3…`：行内应只剩带 vout 的 4 字段条目。

## 业务影响（必须知晓）

11,068,196,528 sat 的「库存」是索引幻影：这些输出早已被池子自身的拆分/补充 gas 链路消费（例如 ff797203:2000 2.99 亿 sat 已由 a066dd0b 消费并拆成 2000 个 100,300 sat 的 gas 块，链上 18,103 个确认）。修复后 assist 的 Job-Topup-auto 会看到真实库存（1LFYPB 仅 175,808 sat，不足单笔 500,000 补贴），补货仍会失败——**reward 池需要业务侧重新注资**，这不是索引层能解决的。

## 后续建议

- 其它地址可能残留同样的错归属记录（本工具按需扩 `-addresses` 即可增量修复；全量扫描可仿照 tools/scan_missing_spends 做 shard 遍历版）。
- 监控点：`[UTXO] WARNING: N unresolved dbQueryPoints` 每日增量应趋近于 0；不再增长说明归属链路已闭合。

## 2026-10-25 增量修复（两个用户反馈地址）

用户反馈 14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u、1GBaPNmYdRsivpYn2vtHM1NcJBj8gRsugj 钱包转账报 Insufficient balance。诊断结论：同款幻影余额——每个地址一个大额 vout=2 UTXO 在链上已花费但 spendStore 无记录（节点 gettxout 逐 outpoint 验证）：

- addr1：`8888f24e…:2` = 1,964,953,902,191 sat，2026-06-22 被 `769e574a…` 花费（blocktime 1782103591，高度 178466）
- addr2：`2994fc81…:2` = 412,328,293,705 sat，2026-06-22 被 `3b9cb327…` 花费（blocktime 1782126434，高度 178502；同一 tx 的另一笔花费 2b41b920:2 有记录，此笔被 unresolved 丢弃）

花费方定位方法：节点全链区块扫描（`getblockbyheight <h> 2` 字节级子串搜 vin 引用，27,371 块 / 454s，脚本存 47.239.239.128:/tmp/scan_spender.py）+ `getrawtransaction` 复核。`grep_spend_store` 对 sandbox 全库 grep 确认两笔记录是被丢弃而非错归属到其它地址。

修复（停容器窗口 7 秒）：

```bash
# 注意：生产活库是 /mnt2/higun_from_8_217/data（docker bind → /app/data），
# 不是 /mvc/higun_mvc/data（那是 2026-05-30 从 8.217 迁移前的旧快照，spend 行停在 5 月底）
/tmp/fix_single_spend -data-dir /mnt2/higun_from_8_217/data -shards 4 \
  -address 14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u \
  -record 8888f24e8de28300e519b934c9adc4517bea7f76929c5b6033a740a621ea2d15:2@1782103591@769e574a11a7ae6b92f41440b0032cb36cfc6b99258a572e3c94746d5121c9e2
/tmp/fix_single_spend -data-dir /mnt2/higun_from_8_217/data -shards 4 \
  -address 1GBaPNmYdRsivpYn2vtHM1NcJBj8gRsugj \
  -record 2994fc817a5bd51b0c7a1ea4b9029f7adf7317ab252f149ba3b5c2c70170568f:2@1782126434@3b9cb3276559c8af9572f39ea5217337f3f5a0cf5c55616c939c497dd9a60818
/tmp/repair_shifted_spends -data-dir /mnt2/higun_from_8_217/data -shards 4 -apply -clear-balance \
  -addresses 14tCnL2uyfnbpKHfEC7ro53JccxQyFbo2u,1GBaPNmYdRsivpYn2vtHM1NcJBj8gRsugj
```

验收：addr1 `/balance` = 98,597,267,382 sat / 1 UTXO（= /utxos = 节点真值）；addr2 = 9,238 sat / 15（8,878 + 347 + 13×1 sat 灰尘）；mvc_browser 立即同步回真值；回归地址 13ZLeYbq… 观测值不变；panic 0。

资金去向（用户沟通用）：addr2 的 4,123.28 MVC 于 6-22 由 `3b9cb327…` 整笔（含 2,040.4 MVC 合计 6,163.7 MVC）打给 `1EQJ4PQ3HTxhxR56NvfAus4daAzjqSL7qk`；addr1 的僵尸 UTXO 被 `769e574a…` 归并后 2,162.85 MVC 找零回 addr1 自身，后经自有链路消耗至 985.97 MVC。

本次工具变更：`repair_shifted_spends -clear-balance` 的清除范围从 touchedRows 扩为 touchedRows ∪ `-addresses`（无 moves 的纯补录场景也能清缓存行）。

## 2026-10-26 跟进：排查与根治工具

- `tools/replay_utxo_rows`（根治存量污染）：扫描 utxoStore 中无 vout 字段的纯 3 字段行（`-txids` 可指定），`-apply` 时按节点 `getrawtransaction` 重建为完整 4 字段快照行（与 indexIncome 序列化一致，幂等，健康行一律跳过；需停容器独占锁）。sandbox 已验证两个僵尸 tx 行 2→3 条目修复正确。全量重放后 processSpend 按显式 vout 归属，unresolved 丢弃与幻影的根源闭合。
- `tools/check_balance_drift`（防再犯）：纯 HTTP 抽样对账，不碰 Pebble 可随时跑/挂 cron。原理：健康地址 `balance − confirmed_utxo_sum ≤ (balance_count − utxo_count) × 1000 + tolerance`，超界即漂移（缺花费记录或收入错归属两类污染都能抓）；抽样源 = 节点最近 N 块的活跃输出地址 + 显式列表；发现漂移退出码 1。生产首跑（5 块 38 地址）即发现 17 个漂移候选，其中 `1Nc1zjzo…` 确认为**收入行错归属**类（1,102.4 MVC 链上未花、金额一致，但输出真实归属别的地址，校验器按地址不符拒绝 → /utxos=0、/balance 虚高）——修复此类需把 income 行迁回真实归属地址，工具待补。
- 全库排查流水线：活库被容器持锁，只读并发打开会失败；先 `ionice -c3 rsync` 拷贝 income+spend（~103GB）到 `/mnt2/scan_snapshot`，再对快照跑 `scan_missing_spends -data-dir /mnt2/scan_snapshot -top 200 -min-value 100000000`（结果 /tmp/scan_missing_results.log），最后对 top 候选用节点 gettxout 审计（47.239.239.128:/tmp/audit_addr.py）分类缺花费 vs 错归属。

## 2026-10-26 晚间：第三地址修复、全库重放取消、巡检上线

- 第三个反馈地址 1Htq9b3ZGo28FmwaRqxLevHbiWKft7CRXS 同款修复：僵尸 `a4d5577e…:4`（30,577.9 MVC）被 `af6c7b4a…` 于 6-22 花费（高度 178,466），找零回本人地址。补录+清缓存后三地址（14tCnL…/1GBaPN…/1Htq9b…）全部通过节点级逐 outpoint 金标准核验。收款方 1EQJ4PQ3…（125,858 MVC）核验健康无需修复。
- **全库 utxo 重放取消**：快照扫描 9,200 万+行"无 vout"且 100% 命中——4 字段（带 vout）格式 2026-05-30（8ac062a）才引入，此前确认行本就 3 字段，另有海量未上链 mempool 行；"无 vout=污染"对存量不成立。此后以症状驱动流水线替代：drift 巡检 → 节点审计定位僵尸 → fix_spend_batch 补录（秒级窗口）。replay_utxo_rows 保留作定向修复（-txids）。
- drift 巡检上线：`/mvc/higun_mvc/tools/check_balance_drift` + `drift_cron.sh`，crontab 每天 08:10，日志 /var/log/higun_drift.log（漂移 exit 1）。
- 运维教训（两次生产降级事故）：2 核生产机重活必须串行+限速（nice/ionice/GOMEMLIMIT/WORKERS=1），任何停机/降级前告知用户、超 15 分钟立即通报；/tmp 重启即清，工具与中间产物放 /mvc/higun_mvc/tools 或及时重传。
