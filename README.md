# ai-code-reviewer

基于 Go + PostgreSQL + RabbitMQ + Redis 构建的**高可靠异步 AI 代码审查系统与 PR 审查 Agent**。项目针对 CI/CD 接入大模型代码审查时的 Webhook 超时、重复投递、Token 成本失控、跨文件语义缺失与 PR 评论丢失等工程问题，提供从**可靠异步底座 → 成本漏斗与双模型路由 → 固定提交 Go AST 检索 → 原生 Function Calling PR Agent → 可恢复行级回写**的完整闭环，并附带嵌入式可观测工作台与可复现的质量/成本评测套件。

---

## 核心能力一览

- **原生 Function Calling PR 审查 Agent**（[详细说明](docs/pr-agent.md)）：Worker 支持 Chat Completions 原生工具调用（`AGENT_ENABLED=true`，仅作用于 `pull_request` 任务），提供 `get_file`、`get_function`、`get_symbol`、`find_references`、`search_code`、`get_diff`、`get_review_history` 七类只读工具。所有外部身份与提交 SHA 由服务端绑定，共享轮数/工具次数/Token 预算，触达上限时优雅收尾并严格校验评论落在原分块新增行上。
- **固定提交 Go AST 仓库级理解**：从事件锁定的 `head_sha` 沿 `commit -> tree -> blob` 拉取并校验 SHA-1，结合 `go.mod` 与目录均衡配额建立纯内存 Go AST 索引（无外部构建、无命令执行），支持结构体字段、常见局部变量/构造函数与接口方法引用分析，并允许 Agent 受限按需补查未预加载源码。
- **三层成本漏斗与双模型分级路由 (`risk-route-v1`)**：噪声过滤 → Hunk 精准分块 → 普通/旗舰分级路由与自动升级，配合两阶段调用账本、分块重试断点缓存与 `math/big.Rat` 精确费用核算。
- **高可靠异步执行与可恢复 PR 行级回写**：双层入站幂等（Redis Lua 短锁 + PostgreSQL 唯一键）、Transactional Outbox + `FOR UPDATE SKIP LOCKED`、Worker 并发池租约心跳与优雅排空，以及 PR 回写状态持久化、最新 Head 过期跳过、评论去重标记与 Relay 异步补发。
- **离线可复算的质量评测体系**（[评测报告](docs/quality-eval.md)）：`cmd/ab-eval` 内置 38 个标注样例（含 6 对单跳跨文件正反例与 3 对双跳多文件正反例），支持 A/B/C/D/E/F 六组对照、二分图一对一判分、美元预算护栏与离线 `-replay` 重算。

---

## 项目背景

将大模型直接同步接入研发 CI/CD 代码审查链路，通常会面临五类工程难题：
- **Webhook 超时与重复投递**：LLM 审查耗时数秒至数十秒，同步处理易超出 GitHub Webhook 的 10 秒限制；重放或人工 Redeliver 易引发同一提交反复计费。
- **消息可靠性与双写不一致**：数据库写任务与发 MQ 之间缺乏事务保障，容易产生任务滞留或消息丢失；审查完成后直接回写 GitHub 遇网络抖动也容易静默丢评论，或旧提交晚到覆盖新提交讨论。
- **高成本与上下文溢出**：全量 Diff 夹杂锁文件、依赖目录与生成代码，直接送入旗舰模型既浪费 Token 又易爆窗口。
- **纯 Diff 缺少跨文件上下文**：只看单文件补丁无法判断被调函数契约、单位换算、空指针返回值或上层调用方数组边界，导致高漏报与高误报。
- **费用黑盒与重试浪费**：缺乏调用级账本与轨迹观测，失败、升级与多轮 Agent 调用难以审计成本和定位问题。

---

## 系统架构

```mermaid
flowchart TB
    subgraph Entry["接入层"]
        GH["GitHub Webhook\n(push / pull_request)"]
        Browser["Web 工作台 / Admin API"]
    end

    subgraph Control["控制面 (cmd/server)"]
        WH["Webhook Listener (:8092)\nHMAC-SHA256 / 仓库白名单 / 1MiB 限流"]
        Admin["Admin & UI Listener (:8091)\nEmbedded SPA / /reviews / /api/metrics"]
        RedisGate["RedisGate\nSET NX PX 短锁 + Lua 原子释放"]
    end

    subgraph Storage["存储与消息基础设施"]
        Redis[("Redis 7\n入站短锁")]
        PG[("PostgreSQL 17\n任务 / 幂等 / Outbox / 调用账本 / 回写状态")]
        MQ["RabbitMQ 4\nTasks Queue + DLX/DLQ"]
    end

    subgraph Execution["异步调度与执行面"]
        Relay["Outbox Relay (cmd/relay)\nSKIP LOCKED 投递 / 过期租约回收 / PR 回写异步补发"]
        Worker["Worker Pool (cmd/worker)\n并发消费 / 租约心跳 / 优雅排空"]
        Pipeline["Token Planner + Risk Router + PR Agent\n过滤 -> 分块 -> 路由 -> Go AST 检索 -> 单轮或多轮工具审查 -> 按需升级"]
    end

    subgraph External["外部上游"]
        GHAPI["GitHub REST API\n固定 SHA Diff & 源码 / 最新 Head 校验 / PR 行级回写"]
        LLM["OpenAI-Compatible LLM\nTier 1 (Cheap) & Tier 2 (Flagship) + Native Tools"]
    end

    GH -->|POST /webhook/github| WH
    Browser -->|HTTP / Bearer Auth| Admin
    WH --> RedisGate
    RedisGate -.->|故障自动降级 PG| Redis
    WH -->|单事务: delivery + task + outbox| PG
    Admin -->|查询 / 8-CTE 指标快照 / 手动提交| PG

    Relay -->|FOR UPDATE SKIP LOCKED| PG
    Relay -->|Publisher Confirm| MQ
    Relay -.->|失败回写异步补发| GHAPI
    MQ -->|Prefetch Deliveries| Worker
    Worker -->|Claim / RenewLease / Ledger / Complete| PG
    Worker --> Pipeline
    Worker --> GHAPI
    Pipeline --> LLM
```

---

## 核心技术亮点

- **双端口安全隔离与双层幂等防重**
  - 分离 `:8091`（管理 API + 嵌入式 Web 工作台，支持可选 `ADMIN_API_TOKEN` Bearer 鉴权）与 `:8092`（仅暴露 `POST /webhook/github`，无任何查询或 UI 路由）。
  - 入站采用 **Redis `SET NX PX` + Lua 原子 owner 校验释放** 作为高并发短锁，Redis 故障时无感降级至 **PostgreSQL `github_deliveries` 主键唯一约束 + SHA-256 指纹校验**，精确区分 `200 Replayed`、`409 delivery_in_progress` 与 `409 delivery_conflict`。
- **Transactional Outbox、可恢复异步执行与可靠 PR 回写**
  - 任务提交与 `review_outbox` 单事务原子落库，由 `cmd/relay` 通过 `FOR UPDATE SKIP LOCKED` + RabbitMQ **Publisher Confirm** 投递，并周期回收过期租约。
  - `RunPool` 对齐 `WORKER_CONCURRENCY` 与 Prefetch 并发消费，具备 `panic` 隔离、租约心跳续期（失租即取消止损）与 `SIGTERM` 优雅排空。
  - 开启回写时，`Complete` 事务原子登记 `writeback_status='pending'`；回写前校验 PR 最新 `head.sha`（旧提交标 `stale` 跳过）并附带任务去重标记；遇 422 降级 PR 汇总评论，遇临时错误由 `cmd/relay` 异步退避补发且**不再重调大模型**。
- **三层成本漏斗：噪声过滤 + Hunk 精准分块 + 双模型分级路由 (`risk-route-v1`)**
  - 确定性过滤锁文件、依赖目录与生成物；基于 `ParsePatch` 按完整 hunk 装箱并锚定新文件 `added_lines`，支持 `char-class-v2` / `byte-v1` 估算器与 `errgroup.SetLimit` 有界并发。
  - 常规小改动走低成本普通模型（`cheap`），敏感路径/SQL/并发/事务/加密/超规模直达旗舰模型（`flagship`）；支持非法输出与高危问题级联升级、重试分块指纹缓存、两阶段账本 `(task_id, attempt, chunk, tier)` 与 `math/big.Rat` 精确算费。
- **仓库级 Go AST 理解与受控 PR Agent 多轮审查**
  - 从事件固定 `head_sha` 读取并验真源码（含 `go.mod` 模块路径解析、同目录/导入包/兄弟调用方均衡配额与受限按需补查），零构建开销实现纯内存 AST 符号与引用索引。
  - PR Agent 开放 7 个只读工具（含结构体/常量/接口查询 `get_symbol` 与同 PR 历史摘要 `get_review_history`），任务内多块及升级共享精确预留/释放预算与 `gctx` 联级取消，工具结果按最终 JSON 体积自适应裁剪且不落库正文。
- **嵌入式可观测工作台与可复现评测**
  - Go `//go:embed` 单文件 SPA（零前端构建依赖 + 动态 SHA-256 CSP），`GET /api/metrics` 通过单条 8-CTE 查询原子聚合全局指标，任务详情直观展示分块账本、路由决策、Go 上下文引用、PR Agent 逐轮工具轨迹与 PR 回写状态。

---

## 快速体验与验证（无需密钥或数据库）

以下命令均完全离线运行，直接验证 PR Agent 跨文件多轮查证、质量评测演练与真实样本离线重算：

```bash
# 1. 本地模拟 GitHub 与模型复现 PR Agent 三轮跨文件审查
go test -count=1 -v ./internal/tokenreview -run '^TestPRAgentCrossFileReview$'

# 2. 离线演练 38 个样例的 A/B/C/D/E 策略（不调用模型）
go run ./cmd/ab-eval -groups A,B,C,D,E

# 3. 按当前数据集标注离线重算已保存的真实模型评测结果
go run ./cmd/ab-eval -replay docs/quality-sample.json
go run ./cmd/ab-eval -replay docs/agent-eval-sample.json
```

### 真实模型对照摘要（14 例合成 PR · C / D / E 同条件实测）

使用 `deepseek-flash`（普通）+ `kimi-k3.1-pro`（旗舰），覆盖基础对照、6 例单跳跨文件正反例与 6 例双跳跨 3 文件正反例（完整原始明细见 [agent-eval-sample.json](docs/agent-eval-sample.json)，离线可 `-replay` 复核）：

| 组别 | 有效报告 | TP / FP / FN | Precision | Recall | F1 | 估算总费用 (USD) | P50 / P95 耗时 |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **C（仅 Diff + 过滤路由）** | 14/14 | 1 / 2 / 6 | 33.3% | 14.3% | 20.0% | 0.01916220 | 3.06s / 11.63s |
| **D（+ 静态 1-hop Go AST）** | 14/14 | 6 / 3 / 1 | 66.7% | 85.7% | 75.0% | 0.05309990 | 2.91s / 55.17s |
| **E（+ PR Agent 多轮工具）** | 14/14 | 6 / 1 / 1 | **85.7%** | **85.7%** | **85.7%** | 0.06133190 | 4.32s / 23.95s |

> 单跳依赖下 D 组已可 3/3 命中且更省 Token；双跳跨 3 文件场景下 E 组通过自主多轮追查消除 2 处正常对照误报并补中双跳调用方越界缺陷。详见 [Go 仓库上下文与 PR Agent 质量评测](docs/quality-eval.md)。

---

## 快速开始（本地完整异步链路）

### 环境要求

- Go `1.25.0+`
- Docker 与 Docker Compose（PostgreSQL 17、RabbitMQ 4、Redis 7）

### 一键启动（Windows PowerShell）

```powershell
./scripts/verify-and-start.ps1
```

启动完成后打开浏览器访问：`http://127.0.0.1:8091`

### 分步手动启动（macOS / Linux / Windows）

1. **启动基础设施并执行数据库迁移**

   ```bash
   # Linux / macOS
   source ./scripts/demo-env.sh
   # Windows PowerShell: . ./scripts/demo-env.ps1

   docker compose up -d --wait
   go run ./cmd/migrate up
   ```

2. **分别启动服务进程**（各终端先加载环境脚本）

   ```bash
   go run ./cmd/server                                          # 管理 API & Web UI (:8091) + Webhook (:8092)
   go run ./cmd/relay                                           # Outbox 投递、租约恢复与 PR 回写补发
   go run ./cmd/worker                                          # 异步任务消费与审查执行
   go run ./cmd/fake-github -changes examples/token-diff.json   # 离线模拟 GitHub API (:8097)
   ```

3. **发送模拟 Webhook 体验完整链路**

   ```bash
   go run ./cmd/send-webhook -no-wait
   ```

### 接入真实模型与 GitHub

参考 [.env.example](.env.example) 在进程环境中配置关键变量后重启（Go 进程不自动加载 `.env`）：
- **真实模型 / 双模型路由**：设置 `REVIEW_MODE=openai-compatible`，单模型配 `LLM_*` 或开启 `LLM_ROUTING_ENABLED=true` 分别配置 `LLM_CHEAP_*` 与 `LLM_FLAGSHIP_*`。
- **Go 上下文预检索 / PR Agent**：静态预检索设 `REPO_CONTEXT_TOKENS=1500`（默认 `0` 关闭，文件上限 `REPO_CONTEXT_MAX_FILES=48`）；PR Agent 在 Worker 设 `AGENT_ENABLED=true`（详见 [docs/pr-agent.md](docs/pr-agent.md)）。
- **真实 GitHub 与 PR 回写**：设置 `GITHUB_API_URL=https://api.github.com`、`GITHUB_TOKEN`、`GITHUB_WEBHOOK_SECRET`、`GITHUB_ALLOWED_REPOS`，公网隧道**仅转发至 `:8092`**；在 Worker 与 Relay 同时设置 `GITHUB_POST_REVIEW_ENABLED=true` 以启用行级评论回写与异步补发。

---

## 本地资源端口一览

| 服务 / 组件 | 默认地址 | 说明 |
| :--- | :--- | :--- |
| 管理 API & Web 工作台 | `127.0.0.1:8091` | UI 入口、`/reviews`、`/api/metrics`、`/health`、`/ready` |
| GitHub Webhook 入口 | `127.0.0.1:8092` | 仅暴露 `POST /webhook/github`，与管理端口隔离 |
| 离线模拟 GitHub API | `127.0.0.1:8097` | 本地演示专用（`cmd/fake-github`） |
| PostgreSQL 17 | `127.0.0.1:5438` | 业务库 `ai_code_reviewer`，测试库 `ai_code_reviewer_test` |
| RabbitMQ 4 | `127.0.0.1:5676` / `15676` | AMQP 端口 / 管理控制台，前缀 `ai-code-reviewer.review` |
| Redis 7 | `127.0.0.1:6382` | 入站短锁，键前缀 `ai-code-reviewer.review` |

---

## 测试与验证

```bash
# 1. 运行纯单元测试与竞态检测（无需外部中间件）
go test -race -count=1 ./internal/... ./web/... ./cmd/ab-eval

# 2. 运行含真实 PostgreSQL / RabbitMQ / Redis 的完整集成测试
source ./scripts/test-env.sh   # Windows PowerShell: . ./scripts/test-env.ps1
docker compose up -d --wait
go test -count=1 ./...
```

---

## 工程设计文档

- [PR 审查 Agent 工具权限、预算与回写设计](docs/pr-agent.md)
- [Go 仓库上下文与 PR Agent 质量评测报告](docs/quality-eval.md)（含可复算真实模型样本 [quality-sample.json](docs/quality-sample.json) 与 [agent-eval-sample.json](docs/agent-eval-sample.json)）
- [系统架构与可靠性工程设计](docs/architecture.md)：进程拓扑、双层入站幂等、Transactional Outbox、Worker 租约心跳、Schema 约束与 8-CTE 指标快照
- [Token 削减策略、模型分级路由与成本观测设计](docs/token-optimization.md)：三层成本漏斗、Hunk 精准分块、`risk-route-v1` 规则矩阵与两阶段调用账本
- [性能基准、压力测试与历史 LLM 成本 A/B 报告](docs/benchmark.md)

---

## 已知边界

- Go AST 索引面向中小规模 Go 仓库（单次预加载最多 64 文件，按需补查最多 8 文件），不执行 `go build` 或完整类型检查，动态派发与多语言语义分析暂未覆盖。
- 评测样本目前为人工构建的合成 PR（含单跳与双跳跨文件正反例）与内存快照；实际生产耗时还需叠加 GitHub API 网络延迟与模型厂商波动。

---

## License

本项目采用 [MIT License](LICENSE) 开源协议。
