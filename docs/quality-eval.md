# Go 仓库上下文与 PR Agent 质量评测

本页记录两轮离线可复算的真实模型对照实验：
1. **A / B / C / D 四组对照（8 例，[quality-sample.json](quality-sample.json)）**：验证过滤、分级路由与单跳静态 Go AST 预检索的收益。相同模型下，C 组命中 1/4，D 组命中 4/4。
2. **C / D / E 三组对照（14 例，[agent-eval-sample.json](agent-eval-sample.json)）**：覆盖 2 例基础对照、6 例单跳跨文件正反例与 6 例双跳跨 3 文件正反例，直接对比**纯 Diff（C） vs 静态 1-hop AST（D） vs 原生工具调用 PR Agent（E）**。**E 组将精确率从 66.7% 提升至 85.7%、F1 从 75.0% 提升至 85.7%，消除 2 处多跳正常对照误报并补中双跳调用方越界缺陷**；同时暴露了工具参数误传 `path` 耗尽额度的真实边界。

每组对各样例只测一次，用于解释不同检索机制的优劣边界，不能直接推算生产召回率。

## 一、C / D / E 真实模型对照（静态 AST vs PR Agent）

离线复核本轮 14 例真实结果（无需密钥、数据库或网络）：

```bash
go run ./cmd/ab-eval -replay docs/agent-eval-sample.json
go test -count=1 -v ./cmd/ab-eval -run TestPublishedAgentSample
```

| 组别 | 有效报告 | TP / FP / FN | 精确率 | 召回率 | F1 | 高危召回 | 行定位 |
|---|---:|---:|---:|---:|---:|---:|---:|
| C 过滤 + 分级路由（仅 Diff） | 14/14 | 1 / 2 / 6 | 33.3% | 14.3% | 20.0% | 14.3% | 100.0% |
| D + 静态 1-hop Go AST | 14/14 | 6 / 3 / 1 | 66.7% | 85.7% | 75.0% | 85.7% | 100.0% |
| E + PR Agent 多轮工具调用 | 14/14 | 6 / 1 / 1 | **85.7%** | **85.7%** | **85.7%** | **85.7%** | 100.0% |

| 组别 | 实测总 Token | 估算美元 | 均次估算美元 | P50 / P95 秒 | Agent 行为（均轮 / 均工具 / 未命中率） |
|---|---:|---:|---:|---:|---|
| C | 14,282 | 0.01916220 | 0.00136873 | 3.06 / 11.63 | — |
| D | 19,046 | 0.05309990 | 0.00379285 | 2.91 / 55.17 | — |
| E | 83,320 | 0.06133190 | 0.00438085 | 4.32 / 23.95 | 3.21 轮 / 5.21 次 / 20.5%（58 命中 / 15 未找到） |

- **路由分布**：14 例中 12 例路由至 `deepseek-flash`（0.3 / 1.2 USD/百万 Token），2 例（`pr-33`/`pr-34` 含 `billing` 敏感路径）路由至 `kimi-k3.1-pro`（2.0 / 10.0 USD/百万 Token）。`E/pr-34` 首次遇旗舰端点 HTTP 429 后单独补跑成功，原 429 记录保留在 `prior_429` 中，未记为零费用。
- **单跳 vs 双跳机制对比**：
  - **单跳跨文件（`pr-09`..`pr-14`）**：D 组与 E 组均达到 **3/3 命中且 0 误报**，但 D 组仅需单轮请求，成本与延迟显著低于 E 组，证明简单单跳依赖场景下静态预检索性价比更高。
  - **双跳跨 3 文件（`pr-33`..`pr-38`）**：静态 1-hop 索引只能看到中间文件，因此 D 组在 `pr-37`（`hash.go -> router.go -> pool.go` 4 元数组越界）漏报，并在安全对照 `pr-34`、`pr-38` 上因看不到第 2 跳定义产生 2 个误报；E 组在 `pr-35`/`pr-36`、`pr-37`/`pr-38` 上自主多轮追到第 2 跳（`store.go`、`pool.go`），精准命中缺陷且在安全对照上零误报。
  - **真实失败复盘（`E/pr-33`）**：旗舰模型在前两轮向 `get_function`/`get_symbol` 误传了调用方文件路径 `path`，引发 3 次 `not_found` 耗尽 6 次工具上限，未能读取 `pkg/billing/rates.go`，在收尾轮将缺陷报告为“缺少 `unitPrice` 定义”而非单位换算错误。该实测直接驱动了后续在工具描述中明确强调“不确定定义所在文件时请省略 `path`”。

---

## 二、早期 A / B / C / D 四组对照（8 例）

在仓库根目录执行以下命令。两条命令都离线运行，无需密钥、数据库或 Docker。

```bash
go run ./cmd/ab-eval -replay docs/quality-sample.json
go test -count=1 -v ./cmd/ab-eval -run TestPublishedSample
```

[原始问题、用量与逐例结果](quality-sample.json)按组保存。`-replay` 读取已存的模型问题和用量，按当前数据集的标注重新计算匹配、费用和汇总。它按样例 ID 关联，使用自定义报告时应同时指定对应的 `-dataset`。测试会重建本报告中每个分块的输入指纹、路由层级和证据位置，检查重算结果。

| 组别 | 有效报告 | TP / FP / FN | 精确率 | 召回率 | F1 | 高危召回 | 行定位 |
|---|---:|---:|---:|---:|---:|---:|---:|
| A 全量 Diff，旗舰 | 7/8 | 1 / 0 / 3 | 100% | 25% | 40.0% | 25% | 1/1 |
| B 过滤 Diff，旗舰 | 8/8 | 1 / 0 / 3 | 100% | 25% | 40.0% | 25% | 1/1 |
| C 过滤，分级路由 | 8/8 | 1 / 1 / 3 | 50% | 25% | 33.3% | 25% | 1/1 |
| D 过滤，分级路由和 Go AST | 8/8 | 4 / 1 / 0 | 80% | 100% | 88.9% | 100% | 4/4 |

| 组别 | 实测输入 / 输出 Token | 总 Token | 估算美元 | 每例估算美元 | P50 / P95 秒 |
|---|---:|---:|---:|---:|---:|
| A | 7,776 / 8,664 | 16,440 | 0.10219200 | 0.01277400 | 15.81 / 122.37 |
| B | 4,830 / 6,341 | 11,171 | 0.07307000 | 0.00913375 | 11.03 / 75.71 |
| C | 4,438 / 2,977 | 7,415 | 0.00490380 | 0.00061298 | 4.07 / 5.54 |
| D | 4,855 / 2,585 | 7,440 | 0.00455850 | 0.00056981 | 2.85 / 4.94 |

- A、B 使用 `kimi-k3.1-pro`。C、D 的 8 例均路由到 `deepseek-flash`，未触发升级。四组使用 `review-v3-context`。D 多发了 417 个输入 Token，输出少了 392 个 Token。输出长度和网络时延有波动，不能据此断言检索节省费用或加速模型。
- 32 次最终尝试已知用量的估算费用合计 **0.18472430 美元**。每百万输入 / 输出 Token 的本地单价分别为旗舰 2 / 10 美元、普通 0.3 / 1.2 美元。按请求端点计价，实际扣费以供应商账单为准。
- 早期并行运行出现 HTTP 429，后续对限流样例串行补跑并拉开请求间隔。A 的 11 次和 B 的 5 次限流记录保留在 `prior_429`，均未返回用量，未记成零费用。表格仅汇总最终尝试，耗时从本地发起审查算起，排除之前的限流和等待。样例使用内存快照，耗时不含访问 GitHub。
- A 的 `pr-04-generated-pb` 返回了 4,096 个输出 Token，达到请求上限，未得到有效报告。保留失败状态、用量和耗时。这个样例没有标注缺陷，失败不等于判定代码正常。CLI 的“成功样例规划输入”仅累计成功返回计划的样例，不能拿该列比较不同成功数的组。

## 看一次实际命中

`pr-13` 和 `pr-14` 都只改了 `pkg/store/service.go` 的第 3 行。

```diff
 func bucket(key uint32) uint32 {
-    return key % 4
+    return key % 8
 }
```

D 从 `pkg/store/policy.go` 反向检索到调用方 `load`。在 `pr-13` 中，调用方的数组仍然只有四项。

```go
func load(key uint32) int { var counts [4]int; return counts[bucket(key)] }
```

当 `key=5` 时，下标从 1 变成 5，超过数组上界。D 把问题定位在 `service.go:3`。`pr-14` 的数组有八项，D 没有报错。C 在这个正常样例上推测存在历史持久化分桶数据，给出的代码没有这项证据。

| 配对样例 | Diff 外的差别 | C 的目标命中 | D 的目标命中 |
|---|---|---:|---:|
| 09 / 10 | `shippingFee` 按美元或美分返回，调用方需要美分 | 0/1 | 1/1 |
| 11 / 12 | `lookup` 在非法 ID 下返回 nil 或默认用户 | 0/1 | 1/1 |
| 13 / 14 | `load` 用 4 项或 8 项数组接收新的下标 | 0/1 | 1/1 |

另外两例中，`pr-03-simple-bug` 包含除零，四组均命中。D 同时指出 `ok * 100` 可能发生整数溢出，这个风险成立，但预先的标注只列了除零。为保留同一套评分规则，这条记录仍计入未匹配的 FP。`pr-04-generated-pb` 用来观察生成文件和 vendor 噪声的影响。**未匹配项需要人工复核，FP 不能直接等同于已确认的误报。**

## 评分与扩展数据集

[基础样例](../cmd/ab-eval/dataset.go)与[扩展样例](../cmd/ab-eval/cases.go)共 38 例，其中 22 例有 24 个目标，16 例为正常对照。场景包括空指针、越界、协程泄漏、竞争、事务、错误处理、6 对单跳跨文件正反例与 3 对双跳跨 3 文件正反例（`pr-33`..`pr-38`，每对不仅 Diff 一致，1-hop 中间文件也完全一致，仅第 2 跳源码不同）。合成数据尚未经过独立人工标注复核。

[评分代码](../cmd/ab-eval/score.go)按样例在问题与标注之间做一对一最大匹配，之后对全组的数量求和。

- TP 要求路径、精确新增行、`message` 中的中英文正则判据全部命中。只在修复建议里提到关键词不算。标注、分类、样例 ID 和答案不发给模型。正则会受措辞、否定句和标注完整度影响。
- FP 是未匹配的报告，FN 是未匹配的目标。失败样例按没有可用报告处理，目标计入 FN。精确率为 TP / (TP + FP)，召回率为 TP / (TP + FN)，F1 为 2TP / (2TP + FP + FN)。
- 高危召回按标注的 `high` 统计，衡量是否识别目标，未要求模型给出同样的等级。行定位等于严格命中数除以放宽行号后仍匹配同一文件与描述的数量。分母为零显示为 `—`。延迟采用最近秩分位数，8 个样本的 P95 即最大值。
- `issue_to_target` 的键和值均为从 0 开始的数组下标。`calls` 中有请求输入指纹、模型名、用量、单价与耗时。缺少任一次用量时，整组用量和费用标为未知。

```bash
go run ./cmd/ab-eval -out dry.local.json
go run ./cmd/ab-eval -groups A,B,C,D,E
go run ./cmd/ab-eval -export-dataset cases.local.json
go run ./cmd/ab-eval -dataset cases.local.json -groups C,D,E -cases pr-35,pr-36
go run ./cmd/ab-eval -replay docs/quality-sample.json -cases pr-13,pr-14
go run ./cmd/ab-eval -replay docs/agent-eval-sample.json
```

自定义 JSON 使用导出格式。`targets` 必填，正常样例填 `[]`。每个目标给出 `kind`、`file`、`line`、`severity` 和 `pattern`。`snapshot` 是路径到完整新版本 Go 源码的映射，包含变更文件本身，变更行应与 patch 一致。无快照的样例仅用 Diff。旧版 `has_known_bug` 布尔值无法表达这些判据。

默认离线模式不计质量。32 例实跑中 A / B / C / D 分别规划 36,904 / 29,699 / 29,699 / 30,565 个估算输入 Token，四组均完成 32 例。D 选中 12 个片段，C、D 各 24 次普通、8 次旗舰模拟调用。

### 可选的真实调用

只有下面这条命令会调用模型并产生费用。按 [.env.example](../.env.example) 在进程中配置 `REVIEW_MODE=openai-compatible`、`LLM_ROUTING_ENABLED=true`、两个端点、密钥、模型和价格表。本次普通与旗舰的输出上限分别为 2,048、4,096，超时 150 秒，关闭高危自动升级。模型会在不同运行中产生不同答案，复核已有结果请使用上面的 `-replay`。

```bash
go run ./cmd/ab-eval -dry-run=false -groups C,D,E -cases pr-03-simple-bug,pr-04-generated-pb,pr-09,pr-10,pr-11,pr-12,pr-13,pr-14,pr-33,pr-34,pr-35,pr-36,pr-37,pr-38 -max-usd 1.5 -interval 8s -out review.local.json
```

`-interval` 控制两个样例开始时间的最小间隔。`-max-usd` 作用于单次进程，开启后禁用内部 HTTP 重试。每次调用前按组别策略（普通单轮或 Agent 多轮上限）预扣并记录原始预扣额，收到完整用量后按原始预扣额退款并扣减实际费用；缺报价或余额不足时停止，未知用量保留预扣。这是本地估算护栏，无法限制供应商实际结算。`-out` 每个样例完成后更新文件，请选择新的输出路径。

## 在 Worker 启用仓库检索

```powershell
$env:REPO_CONTEXT_TOKENS = '1500'
$env:REPO_CONTEXT_MAX_FILES = '48'
$env:REPO_CONTEXT_TIMEOUT = '8s'
go run ./cmd/worker
```

按 [README](../README.md) 先配置 Worker 所需的队列、数据库和 GitHub。`REPO_CONTEXT_TOKENS` 默认 0，关闭预检索，范围 0–32000；`REPO_CONTEXT_MAX_FILES` 默认 48，范围 1–64。超时需小于任务超时。启用会将部分未改动的源码交给模型，先确认仓库允许这样使用。手动粘贴代码不会访问 GitHub。

1. [GitHub 客户端](../internal/github/snapshot.go)从事件的 `head_sha` 读取[提交](https://docs.github.com/en/rest/git/commits#get-a-commit)、[目录树](https://docs.github.com/en/rest/git/trees#get-a-tree)、可选 `go.mod` 与[文件对象](https://docs.github.com/en/rest/git/blobs#get-a-blob)，验证对象 ID、字节数和内容。只请求配置好的 API 地址，不拉取工作区或执行仓库代码。
2. 默认预加载最多 48 个普通 Go 文件（可配置 1–64），每个最多 128 KiB，并发上限 8。基于 `go.mod` 模块路径识别仓内导入，并在同目录、导入包与兄弟/调用方包之间按目录轮询均衡分配名额，同时保留已验真 Tree 清单支持 Agent 受限按需补查（最多 8 个额外文件）。跳过依赖目录、生成文件后缀、隐藏目录、testdata 和软链接。读取失败、超时、版本不符或目录树截断时退回 Diff，父任务取消或兄弟分块失败则终止。已截取部分文件时在元数据中标记 `partial`。
3. [AST 索引](../internal/repocontext/index.go)按物理行核对新增文本，检索函数、方法、结构体/接口字段、常见局部变量/构造函数、类型、变量、常量和调用方（兼容仓库根包、目录名≠包名与接口方法粗匹配）。优先选新增行直接依赖，再选调用方、所在声明和其他相关声明。过滤已在 Diff 里出现的完整片段，跳过超过 8 KiB 的声明。属于 Go 语法级近似匹配，动态派发与复杂类型推断仍可能影响准确性。
4. [Runner](../internal/tokenreview/context.go)先保留原有 Diff 和路由，按块轮流分配剩余空间。每块最多考虑 32 个候选，选用最多 8 个，复用请求消息估算器检查单块窗口、额外 Token 和全任务输入上限。预算按计划计算，升级复审可能重复计费。最终分块的输入指纹包含片段。上下文只作证据，报告行号仍须属于该块的新增行。
5. 工作台任务详情的“Go 仓库上下文”和 `result.metadata.optimization.retrieval` 展示状态、提交、索引范围、路径、符号、行号、选择原因和额外估算量。检索元数据省略源码正文。默认 `cmd/fake-github` 也提供固定提交，演示时 `divide.go` 会检索到 `stats.go` 中的 `Average`。

## 本地开销和验证边界

```bash
go test ./internal/tokenreview -run TestGitHubToModelContext -v
go test ./internal/tokenreview -run '^$' -bench '^BenchmarkRepoContext$' -benchmem -benchtime=1s -count=3
```

Go 1.27.5，Windows amd64，Ryzen 9 7945HX。16 个内存文件，共 562 个函数，每次重建索引。模拟审查器不访问网络。以下为三轮原始时间与内存分配中位数。

| 配置 | 第 1 轮 ns/op | 第 2 轮 ns/op | 第 3 轮 ns/op | 每次分配字节中位数 |
|---|---:|---:|---:|---:|
| 关闭 | 9,461 | 9,946 | 9,322 | 5,582 |
| 开启 | 1,940,948 | 1,830,705 | 1,959,492 | 935,662 |

本地增量约 1.93 毫秒。线上还需计入 GitHub 网络和 API 配额。GitHub 读取与请求组装使用本机 HTTP 测试服务验证，付费评测仅发合成样例。未在真实 GitHub PR 上发布评论。
