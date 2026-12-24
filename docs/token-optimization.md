# Token 削减策略、模型分级路由与成本观测设计

在面向真实研发团队的 AI 代码审查场景中，直接将全量 Diff 透传给旗舰大模型会面临上下文溢出、噪声文件消耗配额、重试重复计费以及账单不可审计等工程痛点。本文档阐述 `ai-code-reviewer` 在 `internal/tokenreview` 与 `internal/reviewer` 中实现的成本治理体系。

---

## 1. 三层成本漏斗架构

`tokenreview.Runner` 以装饰器模式包装底层 `Reviewer` 接口，在不侵入 HTTP 控制面与队列消费逻辑的前提下，构建了“过滤 → 分块 → 分级路由 → 账本审计”的完整执行管线：

```mermaid
flowchart LR
    Input["原始 ChangeSet / 代码输入"] --> T0["Tier 0: 确定性噪声过滤\n(0 LLM 调用)"]
    T0 --> Plan["Hunk 级精准分块规划\n(预算校验 + 行号锚定)"]
    Plan --> Router{"risk-route-v1\n确定性风险分类器"}
    Router -->|常规小改动 / 纯单测| T1["Tier 1: 普通模型 (cheap)\n低成本初审"]
    Router -->|敏感路径 / SQL / 并发 / 安全 / 超规模| T2["Tier 2: 旗舰模型 (flagship)\n深度审查"]
    T1 -->|输出不合规 / 检出 high 风险| Esc["级联升级 (Cascade Escalation)\n保留初审账本 → 同块转交旗舰"]
    Esc --> T2
    T1 -->|正常通过| Merge["确定性报告合并\n+ big.Rat 费用聚合"]
    T2 --> Merge
```

---

## 2. 确定性文件过滤与 Hunk 级精准分块

### 2.1 噪声过滤策略（Tier 0）

在分块和风险路由前，`Planner` 对原始变更执行确定性路径过滤（不依赖不可信代码注释，也不执行仓库内任何脚本）：
- **目录段完整匹配**：按 `/` 切分路径段精确跳过 `vendor/`、`node_modules/` 等依赖目录，避免误伤 `vendorish/` 等正常业务路径。
- **锁文件与生成物**：跳过 `go.sum`、`package-lock.json`、`yarn.lock`、`pnpm-lock.yaml` 及常见生成代码后缀。
- **JSON 策略**：默认跳过 `.json` 配置文件（可通过 `TOKEN_FILTER_ENABLED=false` 全局关闭）。

原始 `changes` 快照保持不可变；所有跳过文件及其原因（合并 GitHub 拉取阶段与规划阶段的跳过项）统一记录在 `optimization.skipped` 中，并生成 `Plan.FilteredInput` 供后续风险分类器使用，防止被过滤的锁文件误导路由升级。

### 2.2 预算推导与双估算器

单次请求的可用输入预算由服务端强校验保证，规划器与 LLM 客户端共用同一 `MaxOutputTokens` 配置，杜绝“规划预留与实际请求上限不一致”的问题：

```text
单块可用输入预算 = TOKEN_CONTEXT_WINDOW - MaxOutputTokens - TOKEN_SAFETY_MARGIN
约束 1：每块完整 messages（含 System Prompt 与 JSON 包装）估算 <= 单块可用输入预算
约束 2：所有块估算输入之和 <= TOKEN_MAX_TOTAL_PROMPT
约束 3：总分块数 <= TOKEN_MAX_CHUNKS
```

系统内置两种离线、确定性估算器（`TOKEN_ESTIMATOR`）：
- **`char-class-v2`（默认）**：区分 ASCII 字符与多字节 CJK 字符分别折算，显著降低英文源码场景下的保守高估与无意义分块。
- **`byte-v1`**：按 UTF-8 字节 1:1 极保守估算，适合严格防溢出基线对照。

超出预算时返回强类型错误 `model.ErrTokenBudget`，仓储层直接标记任务 `failed (token_budget)`，不触发无效重试。

### 2.3 Hunk 级分块与新文件行号锚定

直接按字节切割 Diff 会破坏 UTF-8 编码、截断 hunk 头部并导致行号漂移。`Planner` 采用以下算法：
1. 复制并按文件路径稳定排序，不修改调用方原始切片。
2. 复用 `github.ParsePatch` 解析并严格校验每个 hunk 的旧/新文件行数，重新生成该 hunk 对应的 `added_lines` 集合。
3. 以完整 hunk 为最小原子单元贪心装箱：尝试合入当前分块并估算完整 Prompt，若超限则封箱开启新分块；若单个 hunk 自身超过单块上限，则整次规划失败，避免已规划分块产生无效计费。
4. LLM 响应解析器（`parseReport`）强制校验每条 `Issue` 的 `file` 和 `line` 必须落在该分块的合法 `added_lines` 内，杜绝模型幻觉越界行号。

### 2.4 有界并发执行与重试分块缓存

- **有界并发分块**：当任务拆分为多个 chunk 且 `CHUNK_CONCURRENCY > 1`（默认 3）时，`Runner` 使用 `golang.org/x/sync/errgroup` 配合 `SetLimit` 并发执行各分块审查；每个 goroutine 写入预分配切片的独立下标槽位，零锁竞争。
- **重试断点续传缓存**：当任务因偶发网络错误进入 `attempt > 1` 重试时，`Runner` 在发起模型调用前通过 `FindSucceededCall` 按 `(task_id, input_sha256, tier, policy_version, prompt_version)` 查询本任务历史已成功的同指纹分块记录，直接复用 `CachedResult`，避免前序已成功分块重复计费。
- **确定性汇总**：多块结果按完整 `Issue` 结构体精确去重（保留同一行的多个不同问题），并使用确定性模板生成总览摘要，不额外消耗一次 LLM 总结调用。

---

## 3. 模型分级路由与级联自动升级（`risk-route-v1`）

当过滤与分块已压缩冗余输入后，进一步降本的核心是**按代码风险分层匹配模型能力**，并遵循**“宁可误升、绝不误降”**的安全原则。

### 3.1 静态分类规则矩阵

`tokenreview.Classify` 对 `Plan.FilteredInput` 执行纯计算分类，命中任一高危条件即直达 Tier 2（旗舰模型 `flagship`），否则路由至 Tier 1（普通模型 `cheap`）：

| 风险维度 | 触发条件 | 说明 |
| :--- | :--- | :--- |
| **敏感路径与 SQL** | 路径段/文件名命中 `ROUTING_SENSITIVE_PATHS`（默认 `auth,security,payment,billing,migrations,middleware,crypto,token,permission,rbac,session`）或 `.sql` 后缀 | 覆盖鉴权、支付、账务、DDL 与加密模块 |
| **高危代码特征**（非测试文件） | 新增代码命中并发原语（`go func`、`sync.Mutex`/`RWMutex`/`WaitGroup`、`atomic.`、`make(chan`、`synchronized`、`pthread_`）、事务/DDL（`BeginTx`、`DROP TABLE`、`ALTER TABLE`）、安全加密（`crypto/`、`hmac.`、`InsecureSkipVerify`、`jwt`、`bcrypt`、`exec.Command`、`eval(`）、底层反射（`unsafe.Pointer`、`reflect.`）或 `interface {` | 纯单元测试文件（`*_test.go`、`*.test.ts`、`test_*.py` 等）豁免关键词升级，但仍受路径与规模阈值约束 |
| **变更规模超阈值** | 过滤后文件数 `> ROUTING_MAX_CHEAP_FILES`（默认 2）或变更行数 `> ROUTING_MAX_CHEAP_LINES`（默认 80） | 控制大范围跨文件变更由旗舰模型统一把关 |

### 3.2 级联自动升级（Cascade Escalation）

为兜底普通模型在边界场景下的能力不足，系统支持分块级自动升级：
- **契约/格式失败升级（`ROUTING_ESCALATE_ON_INVALID=true`）**：当普通模型输出非法 JSON、字段缺失或越界行号（`ErrInvalidResult`）时，系统先将普通模型的失败记录与真实用量完整落库（标记 `escalated=true, escalation_reason="invalid_model_output"`），随即用旗舰模型重跑该分块（标记 `escalated_from="cheap"`）并采纳旗舰输出。
- **高危漏洞复审升级（`ROUTING_ESCALATE_ON_HIGH`，默认 `false`）**：开启后，普通模型一旦检出 `severity == "high"` 问题，自动交由旗舰模型二次核验，降低误报并提升高危修复建议质量。
- **基础设施错误绝不盲目升级**：面对 `429` 限流、`502/503/504` 或网络超时，先在适配器层执行局部指数退避重试（带随机抖动并尊重 `Retry-After`，由 `LLM_MAX_RETRIES` 控制）；仍失败时交由任务级退避重试，不错误归因为模型能力不足。

---

## 4. 调用意图账本与高精度成本核算

### 4.1 先写意图、再写结果

由于外部 LLM API 与本地 PostgreSQL 无法组成分布式事务，直接仅在成功时入库会漏记超时、崩溃和失败调用的真实支出。`Runner` 严格执行两阶段记账：

```text
BeginCall (status='started') → LLM HTTP 请求 → FinishCall (status='succeeded'/'failed', usage, cost)
```

- **复合主键支持双记账**：`review_calls` 主键为 `(task_id, attempt, chunk, tier)`，同一分块的普通初审与升级复审均可独立留痕。
- **防取消丢失账本**：模型请求返回后，使用 `context.WithoutCancel(callCtx)` 叠加短超时 `FinalizeTimeout` 调用 `FinishCall`，确保即便父任务恰好到达超时边界，已发生的计费事实仍能可靠落盘。
- **非幂等外呼的诚实边界**：超时或进程崩溃后遗留的 `started` 记录明示“可能已发生供应商计费”，不会被统计为 0 成本。

### 4.2 严格隔离的三类度量口径

系统在数据库、API 与 Web 看板中严格区分以下三类数值，绝不混用或伪造：

| 指标类别 | 数据来源 | 缺失时表现 | 说明 |
| :--- | :--- | :--- | :--- |
| **规划估算（`baseline` / `filtered` / `planned`）** | 离线估算器 | 无计划时为 `null` | 衡量策略在同一份 Diff 上的输入压缩效果；`planned - filtered` 显式暴露分块 Prompt 重复包装开销 |
| **供应商实际用量（`metadata.usage`）** | 上游响应完整 `prompt`/`completion`/`total` 三元组 | `null`（绝不填 `0`） | Demo 模式或缺失任一字段均为 `null`；仅当供应商明确返回 `0` 时记 `0` |
| **高精度估算费用（`estimated_cost_usd`）** | 实际 `usage` × 对应层级显式价格表 | `null` | 采用 `math/big.Rat` 进行精确有理数运算并保留 8 位小数字符串，避免 `float64` 精度误差 |

开启双模型路由时，普通模型（`LLM_CHEAP_*`）与旗舰模型（`LLM_FLAGSHIP_*`）各自绑定独立价格表与价格版本快照；任务完成时通过 `SumCosts` 汇总全部调用（含升级前的初审费用）。只要任一笔调用用量或单价未知，任务总费用严格返回 `null`。

---

## 5. 工程化 A/B 基准评测口径

当前 `cmd/ab-eval` 支持最多六组对照（A 全量旗舰 / B 过滤旗舰 / C 过滤分级 / D 过滤分级 + Go AST / E 过滤分级 + PR Agent / F 静态 AST + PR Agent），内置 38 个标注样例（含 6 对单跳跨文件正反例与 3 对双跳多文件正反例）。D 组在路由后给各块补充同一固定提交的 Go 声明，E 组开放只读工具由模型自主多轮查证；所有成本与预算护栏均按请求端点的真实回包用量与配置单价核算。详见[检索预算、样例与评测结果](quality-eval.md)。

如需评估策略在特定代码库上的真实收益，应遵循以下可复现评测标准（配套只读统计 SQL 见 `scripts/token-metrics.sql`）：
1. **固定变量**：锁定样本集、`base_sha`/`head_sha`、模型实际版本、Prompt 版本与输出上限，以独立 Delivery ID 分别提交对照组与实验组。
2. **全量账本口径**：基于 `review_calls` 统计每任务所有 Attempt（含失败、重试、升级）的真实 Token 与费用，不得剔除失败样本或把未知记录记为零。
3. **成本与质量联合评估**：同步对比每任务平均总 Token、估算费用、普通模型命中率/升级率、各层级失败率与 P95 耗时，并结合人工抽检核验漏洞召回率与误报率，确认压缩与降级未以牺牲关键缺陷检出为代价。
