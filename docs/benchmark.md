# 性能基准、压力测试与 LLM 成本 A/B 评测报告

> 本文档记录 `ai-code-reviewer` 在本地真实环境下的微基准（Go Benchmark）、入站吞吐与并发幂等压测以及真实 LLM 双模型分级路由 A/B 评测数据。所有结果均可通过仓库内命令复现。

## 测试环境
- CPU / OS：AMD Ryzen 9 7945HX with Radeon Graphics / Windows 11 / Go 1.26.2
- 中间件：Docker Compose（PostgreSQL 17、RabbitMQ 4.2、Redis 7.4）

---

## 1. 核心纯计算微基准（Go Benchmark）

复现命令：
```bash
go test -run='^$' -bench='^Benchmark(ParsePatch|PlannerPlan|Classify)$' -benchmem -count=3 ./internal/github ./internal/tokenreview
```

| Benchmark 用例 | 单次耗时 (`ns/op`) | 内存分配 (`B/op`) | 分配次数 (`allocs/op`) | 说明 |
| :--- | ---: | ---: | ---: | :--- |
| `BenchmarkParsePatch/Small_1Hunk_10Lines` | `530` | `576` | `5` | 单 hunk unified diff 解析与校验 |
| `BenchmarkParsePatch/Medium_5Hunks_100Lines` | `4396` | `4839` | `16` | 中等改动量解析 |
| `BenchmarkParsePatch/Large_20Hunks_400Lines` | `18716` | `19552` | `48` | 大型 400 行多 hunk 严格校验 |
| `BenchmarkPlannerPlan/FilterOn_CharClassV2` | `280598` | `331158` | `213` | 开启噪声过滤 + `char-class-v2` 分块 |
| `BenchmarkPlannerPlan/FilterOff_CharClassV2` | `1434239` | `1102996` | `327` | 关闭噪声过滤对照组 |
| `BenchmarkClassify/SimpleChange_Cheap` | `826` | `288` | `7` | `risk-route-v1` 静态路由分类耗时 |
| `BenchmarkClassify/LargeMultiFile_Flagship` | `209022` | `156912` | `112` | 多文件高危命中分类耗时 |

---

## 2. Webhook 入站吞吐与 100 并发幂等风暴

复现命令：
```bash
go run ./cmd/bench-webhook -mode=throughput -c 20 -n 500
go run ./cmd/bench-webhook -mode=idempotency -c 100
```

| 场景 | 并发度 / 请求量 | 吞吐 / 结果 | P50 / P95 / P99 延迟 | 数据一致性结论 |
| :--- | :--- | :--- | :--- | :--- |
| 入站吞吐（HMAC 验签 + Redis 短锁 + PG 3表事务） | `c=20, n=500` | `2112.4 req/s`（`202` 率 100%） | `7.9ms / 17.4ms / 28.6ms` | 全部 500 条原子落盘任务与 Outbox |
| 并发幂等风暴（Redis 正常） | `c=100` 同 Delivery ID | `202` = 1，其余为 `200 Replayed` / `409 in_progress` | `17ms / 23.7ms / 28.2ms` | PostgreSQL 实查严格仅创建 **1 条**任务 |
| 并发幂等风暴（**停掉 Redis 降级 PG**） | `c=100` 同 Delivery ID | 无 5xx 错误，自动回落 PG 唯一键事务 | `322.7ms / 332.9ms / 338.4ms` | PostgreSQL 实查严格仅创建 **1 条**任务 |

---

## 3. 真实 LLM 成本治理与分级路由 A/B 评测

复现命令：`go run ./cmd/ab-eval -dry-run=false`  
评测模型：`cheap = deepseek-flash`，`flagship = kimi-k3.1-pro`，样本集：`cmd/ab-eval` 内置 8 类典型 PR（含锁文件/生成物噪声、纯单测、除零缺陷、鉴权、并发竞态、SQL DDL、多文件事务）。

### 3.1 默认策略

| 指标 | 对照组（全旗舰无过滤） | 实验组（过滤 + 分级路由） | 变化 / 说明 |
| :--- | ---: | ---: | :--- |
| 样本成功数 | 8 / 8 | 8 / 8 | - |
| 规划估算 Prompt（`char-class-v2`） | 14000 | 6795 | 削减 **51.5%** |
| 真实消耗总 Token | 31963 | 13178 | 削减 **58.8%** |
| 真实估算总费用 (USD) | $0.226702 | $0.063206 | 降本 **72.1%** |
| 模型分层调用分布 (cheap / flagship) | 0 / 8 | 4 / 4 | 级联升级 0 次 |
| 埋点缺陷检出覆盖率 | 5 / 5 | 5 / 5 | 总检出 Issue: 11 vs 12 |
| 单任务耗时 P50 / P95 | 33.598s / 2m5.985s | 12.835s / 38.905s | - |

> **评测口径说明**：
> 1. **统一币种核算**：若跨厂商中存在人民币报价模型，均按固定汇率折算为 USD 并记录于 `PRICE_VERSION`，通过 `math/big.Rat` 精确汇总，避免浮点误差。
> 2. **跨词表（Tokenizer）差异**：不同厂商词表对同一份 Go Diff 与中文 Prompt 存在约 10%~20% 分词计数差异，因此跨厂商场景下以**统一币种的实际账单总费用降幅**与**埋点缺陷召回率**作为核心决策指标，Token 数变化仅作同样本参考。

### 3.2 高危复审策略（开启 -escalate-high=true 级联升级）

复现命令：`go run ./cmd/ab-eval -dry-run=false -escalate-high=true` 

| 指标 | 对照组（全旗舰无过滤） | 实验组（过滤 + 分级路由） | 变化 / 说明 |
| :--- | ---: | ---: | :--- |
| 样本成功数 | 8 / 8 | 8 / 8 | - |
| 规划估算 Prompt（`char-class-v2`） | 14000 | 6795 | 削减 **51.5%** |
| 真实消耗总 Token | 27768 | 14488 | 削减 **47.8%** |
| 真实估算总费用 (USD) | $0.183829 | $0.072111 | 降本 **60.8%** |
| 模型分层调用分布 (cheap / flagship) | 0 / 8 | 4 / 6 | `级联升级 2 次` |
| 埋点缺陷检出覆盖率 | 5 / 5 | 5 / 5 | 总检出 Issue: 12 vs 12 |
| 单任务耗时 P50 / P95 | 37.977s / 1m1.195s | 19.134s / 32.399s | - |