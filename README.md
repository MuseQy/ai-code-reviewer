# ai-code-reviewer

面向研发团队的**高可靠异步 AI 代码审查系统**（Go + PostgreSQL + RabbitMQ + Redis），支持 GitHub Webhook 自动触发与 PR 行级评审回写、双层入站幂等防重、Transactional Outbox 可靠事件投递、租约心跳与优雅排空 Worker 池、Hunk 级精准分块与 Token 预算控制、双模型风险分级路由（`risk-route-v1`）与级联自动升级，以及零前端依赖的嵌入式可观测 Web 工作台。

---

## 项目背景

将大模型引入研发 CI/CD 代码审查链路时，直接同步调用 LLM API 会面临一系列工程难题：
- **Webhook 超时与重复投递**：LLM 审查耗时数秒至数十秒，直接同步处理极易超出 GitHub Webhook 的 10 秒响应限制导致投递超时失败；此外，在支持自动重试的平台（如 GitLab）、接入层网关重试或人工重发（Redeliver）场景下，还会引发同一提交被反复审查与重复计费。
- **消息可靠性与双写不一致**：数据库写任务与发消息队列之间若缺乏事务保障，极易出现任务滞留或消息丢失。
- **高成本与上下文溢出**：全量 Diff 夹杂锁文件、依赖目录与生成代码，直接送入旗舰模型既浪费 Token 又易触发上下文窗口溢出。
- **费用黑盒与重试浪费**：缺乏调用级账本记录，任务失败或重试时难以准确审计实际消耗，且多块审查中前序成功分块容易被重复计费。

`ai-code-reviewer` 以 Go 后端工程实践为核心，解决上述异步可靠性、成本治理与可观测性问题。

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
        PG[("PostgreSQL 17\n任务 / 幂等 / Outbox / 调用账本")]
        MQ["RabbitMQ 4\nTasks Queue + DLX/DLQ"]
    end

    subgraph Execution["异步调度与执行面"]
        Relay["Outbox Relay (cmd/relay)\nSKIP LOCKED 投递 + 过期租约回收"]
        Worker["Worker Pool (cmd/worker)\n并发消费 / 租约心跳 / 优雅排空"]
        Pipeline["Token Planner + Risk Router\n噪声过滤 -> Hunk 分块 -> 分级路由 -> 级联升级"]
    end

    subgraph External["外部上游"]
        GHAPI["GitHub REST API\n固定 SHA Diff / PR 行级回写"]
        LLM["OpenAI-Compatible LLM\nTier 1 (Cheap) & Tier 2 (Flagship)"]
    end

    GH -->|POST /webhook/github| WH
    Browser -->|HTTP / Bearer Auth| Admin
    WH --> RedisGate
    RedisGate -.->|故障自动降级 PG| Redis
    WH -->|单事务: delivery + task + outbox| PG
    Admin -->|查询 / 8-CTE 指标快照 / 手动提交| PG

    Relay -->|FOR UPDATE SKIP LOCKED| PG
    Relay -->|Publisher Confirm| MQ
    MQ -->|Prefetch Deliveries| Worker
    Worker -->|Claim / RenewLease / Ledger| PG
    Worker --> Pipeline
    Worker --> GHAPI
    Pipeline --> LLM
```

---

## 核心技术亮点

- **双端口安全隔离与双层幂等防重**
  - 控制面分离 `:8091`（本机管理 API + Web UI，支持可选 `ADMIN_API_TOKEN` Bearer 鉴权）与 `:8092`（仅暴露 `POST /webhook/github`，无任何查询或 UI 路由）。
  - 入站采用 **Redis `SET NX PX` + Lua 原子 owner 校验释放** 作为高并发短锁，Redis 故障时无感降级至 **PostgreSQL `github_deliveries` 主键唯一约束 + SHA-256 指纹冲突校验**，精确区分 `200 Replayed`、`409 delivery_in_progress` 与 `409 delivery_conflict`。
- **Transactional Outbox 与可恢复异步执行**
  - API 在单一 PostgreSQL 事务中原子写入任务与 `review_outbox` 后立即响应 `HTTP 202`。
  - 独立 `cmd/relay` 进程使用 `FOR UPDATE SKIP LOCKED` 配合 RabbitMQ **Publisher Confirm** 投递消息，并周期性回收租约过期任务。
- **高并发 Worker 池、租约心跳与优雅排空**
  - `RunPool` 按 `WORKER_CONCURRENCY` 与 RabbitMQ Prefetch 对齐并发消费，内置 `panic` 隔离与 `SIGTERM` 优雅排空（`CancelConsume` + `DrainTimeout`）。
  - 任务领取后启动 `StartLeaseHeartbeat` 按 `Lease / 3` 自动续租；一旦租约被回收（`ErrStateConflict`）立即取消执行上下文止损，防止僵尸 Worker 重复调用计费模型。
- **三层成本漏斗：噪声过滤 + Hunk 精准分块 + 双模型分级路由 (`risk-route-v1`)**
  - **Tier 0 过滤与分块**：确定性跳过锁文件、`vendor/`、`node_modules/` 与生成物；基于 `ParsePatch` 按完整 hunk 装箱并严格锚定新文件 `added_lines`，支持 `char-class-v2` / `byte-v1` 双估算器与 `errgroup.SetLimit` 有界并发分块。
  - **Tier 1 → Tier 2 分级路由与级联升级**：常规小改动走低成本普通模型（`cheap`），敏感路径/SQL/并发锁/事务 DDL/加密安全/超规模变更直达旗舰模型（`flagship`）；普通模型返回不合规结构或检出高危问题时自动升级至旗舰复审。
  - **重试断点缓存与高精度账本**：任务重试（`attempt > 1`）按分块 SHA-256 指纹复用历史成功结果；两阶段调用账本（`BeginCall` → `FinishCall`）以 `(task_id, attempt, chunk, tier)` 复合主键留痕，结合 `math/big.Rat` 精确核算双模型费用。
- **GitHub PR 行级评审回写与嵌入式可观测看板**
  - 支持将完成的 PR 审查结果按文件行号回写至 GitHub PR Review Comments，遇 `422` 自动降级为 PR 汇总评论。
  - Go `//go:embed` 内嵌单文件 Web 工作台（零前端构建依赖 + 动态 SHA-256 CSP），`GET /api/metrics` 通过单条 8-CTE PostgreSQL 查询原子聚合任务状态、Token 压缩率、路由命中率/升级率及分层级失败率与成本。

---

## 快速开始（本地离线演示）

### 环境要求

- Go `1.25.0+`
- Docker 与 Docker Compose（用于启动 PostgreSQL 17、RabbitMQ 4、Redis 7）

### 一键启动（Windows PowerShell）

已提供自动化脚本，自动拉起中间件、运行全量测试、执行数据库迁移并启动全部 4 个演示进程（`server`、`relay`、`worker`、`fake-github`）：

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

2. **分别启动服务进程**（各终端先加载 `demo-env.sh` 或 `demo-env.ps1`）

   ```bash
   go run ./cmd/server                                          # 管理 API & Web UI (:8091) + Webhook (:8092)
   go run ./cmd/relay                                           # Outbox 投递与过期租约恢复
   go run ./cmd/worker                                          # 异步任务消费与审查执行
   go run ./cmd/fake-github -changes examples/token-diff.json   # 离线模拟 GitHub API (:8097)
   ```

3. **体验完整链路**
   - 打开 Web 工作台：`http://127.0.0.1:8091`（支持提交示例审查、查看分块调用账本与模型路由观测指标）。
   - 发送模拟 Webhook 触发多文件 Diff 异步审查与幂等重放测试：
     ```bash
     go run ./cmd/send-webhook -no-wait
     ```

### 接入真实模型与 GitHub

复制 `.env.example` 作为参考，设置关键环境变量后重启对应进程（Go 进程不自动加载 `.env`）：
- **真实单模型**：设置 `REVIEW_MODE=openai-compatible`、`LLM_ROUTING_ENABLED=false`、`LLM_BASE_URL`、`LLM_API_KEY`、`LLM_MODEL`（可选配置 `LLM_INPUT_USD_PER_MILLION` / `LLM_OUTPUT_USD_PER_MILLION` 以启用费用核算）。
- **真实双模型分级路由**：设置 `REVIEW_MODE=openai-compatible`、`LLM_ROUTING_ENABLED=true`，并分别配置 `LLM_CHEAP_*` 与 `LLM_FLAGSHIP_*`。
- **真实 GitHub**：设置 `GITHUB_API_URL=https://api.github.com`、`GITHUB_TOKEN`、`GITHUB_WEBHOOK_SECRET`、`GITHUB_ALLOWED_REPOS`，并将公网隧道**仅转发至 `:8092`**；如需 PR 行级回写，设置 `GITHUB_POST_REVIEW_ENABLED=true`。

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
# 1. 运行纯单元测试（无需外部中间件）
go test -count=1 ./internal/... ./web/...

# 2. 运行含真实 PostgreSQL / RabbitMQ / Redis 的完整集成测试
source ./scripts/test-env.sh   # Windows PowerShell: . ./scripts/test-env.ps1
docker compose up -d --wait
go test -count=1 ./...
```

---

## 工程设计文档

- [性能基准、压力测试与 LLM 成本 A/B 评测报告](docs/benchmark.md)
- [系统架构与可靠性工程设计](docs/architecture.md)：进程拓扑、双层入站幂等、Transactional Outbox、Worker 租约心跳、Schema 约束与 8-CTE 指标快照。
- [Token 削减策略、模型分级路由与成本观测设计](docs/token-optimization.md)：三层成本漏斗、Hunk 级精准分块、`risk-route-v1` 规则矩阵与级联升级、两阶段调用账本及 A/B 评测口径。

---

## License

本项目采用 [MIT License](LICENSE) 开源协议。
