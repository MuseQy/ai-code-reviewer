# 系统架构与可靠性工程设计

本文档阐述 `ai-code-reviewer` 的整体架构、异步任务状态机、双层入站幂等、Transactional Outbox、Worker 并发与租约控制、数据模型及安全隔离设计。

---

## 1. 总体架构与进程拓扑

系统采用**控制面与执行面解耦、存储与队列职责分离**的多进程架构，所有后端组件均使用 Go 标准库及最小依赖集构建：

```mermaid
flowchart TB
    subgraph Clients["外部入口"]
        GH["GitHub Webhook"]
        User["Web UI / Admin Client"]
    end

    subgraph ControlPlane["接入与控制面 (cmd/server)"]
        WH["Webhook Listener (:8092)\nHMAC-SHA256 / 仓库白名单 / 1MiB 限流"]
        API["Admin & UI Listener (:8091)\nEmbedded SPA / /reviews / /api/metrics"]
        Gate["RedisGate\nSET NX PX 短锁 + Lua 原子释放"]
    end

    subgraph Infra["持久化与消息基础设施"]
        Redis[("Redis 7\n入口短锁 (无持久化)")]
        PG[("PostgreSQL 17\n事务主存储 / Outbox / 调用账本")]
        MQ["RabbitMQ 4\nTasks Queue + DLX/DLQ"]
    end

    subgraph AsyncPlane["异步调度与执行面"]
        Relay["Outbox Relay (cmd/relay)\nSKIP LOCKED 投递 + 过期租约恢复"]
        Worker["Worker Pool (cmd/worker)\nPrefetch 并发池 / 租约心跳 / 优雅排空"]
        TokenEngine["Token Planner + Risk Router\n噪声过滤 / Hunk 分块 / 分级路由"]
    end

    subgraph Upstreams["外部上游"]
        GHAPI["GitHub REST API\n固定 SHA Diff 拉取 & PR 行级回写"]
        LLM["OpenAI-Compatible LLM\nTier 1 (Cheap) / Tier 2 (Flagship)"]
    end

    GH -->|POST /webhook/github| WH
    User -->|HTTP / Bearer Auth| API
    WH --> Gate
    Gate -.->|短锁 / 故障降级| Redis
    WH -->|单事务: delivery + task + outbox| PG
    API -->|查询 / 8-CTE 指标快照 / 手动提交| PG

    Relay -->|FOR UPDATE SKIP LOCKED| PG
    Relay -->|Publisher Confirm| MQ
    MQ -->|Prefetch Deliveries| Worker
    Worker -->|Claim / RenewLease / Ledger / Complete| PG
    Worker --> TokenEngine
    Worker --> GHAPI
    TokenEngine --> LLM
```

### 进程职责边界

| 进程 | 职责 | 依赖 | 故障隔离特性 |
| :--- | :--- | :--- | :--- |
| `cmd/server` | 双端口 HTTP 监听：`:8091` 提供嵌入式 Web 工作台与管理 API；`:8092` 专用于公网 GitHub Webhook 接收 | PostgreSQL、Redis（可选降级） | 不依赖 RabbitMQ 或 LLM 在线；仅完成入站校验与事务落库后返回 `HTTP 202` |
| `cmd/relay` | 轮询 `review_outbox` 并带确认投递至 RabbitMQ；定期扫描租约过期的 `running` 任务执行恢复 | PostgreSQL、RabbitMQ | 支持多实例水平扩展（行级 `FOR UPDATE SKIP LOCKED`），断线自动重连 |
| `cmd/worker` | 并发消费队列消息、按固定 SHA 拉取 Diff、执行 Token 规划与分级模型审查、写回账本与 PR 评论 | PostgreSQL、RabbitMQ、GitHub API、LLM | 重启或崩溃不影响入站接收；停机执行优雅排空（Graceful Drain） |
| `cmd/migrate` | 嵌入式 SQL 顺序迁移与 SHA-256 校验和验证 | PostgreSQL | 启动前独立执行，通过 `pg_advisory_xact_lock` 防止并发迁移冲突 |

---

## 2. 双层入站幂等设计（Redis + PostgreSQL）

GitHub Webhook 采用至少一次投递语义（且支持人工 Redeliver）。系统对同一 `X-GitHub-Delivery` + 规范化业务来源指纹（`SHA-256(Source)`）提供严格幂等保证，避免重复创建审查任务和重复消耗 LLM Token。

### 2.1 为什么不单独依赖 Redis `SETNX`

纯 Redis `SETNX` 存在两类经典一致性缺口：
1. **持锁崩溃窗口**：拿到锁后未写入数据库即进程退出，若无 TTL 会导致该 Delivery 被永久拒绝。
2. **TTL 过期或缓存失效**：锁超时释放或 Redis 重启后，重放请求仍会穿透并创建重复任务。

因此，本系统将 **Redis 定位为高并发拦截与削峰短锁层**，将 **PostgreSQL 唯一约束与 ACID 事务定位为最终一致性裁判**。

### 2.2 原子加锁与安全释放

- **原子加锁**：使用单条命令 `SET <prefix>:delivery:<sha256(delivery_id)> <owner> NX PX <ttl>`（默认 `TTL=15s`，超时 `300ms`，客户端禁用重试 `MaxRetries=-1`），避免 `SETNX + EXPIRE` 非原子窗口，同时通过哈希固定键长并防止外部输入污染命名空间。
- **Owner 校验与 Lua 原子释放**：锁值为当前请求生成的随机 `task_id`。提交完成后通过 Lua 脚本原子执行 `GET → 比对 owner → DEL`，防止请求 A 因 GC/网络停顿超过 TTL 后误删请求 B 新获取的锁。
- **短超时与自动降级**：Redis 不可用或超时时，记录安全日志并直接放行至 PostgreSQL 唯一键事务兜底，绝不将基础设施故障误判为重复请求。

### 2.3 数据库最终裁判与 409 语义区分

入库事务原子操作三张表：`github_deliveries`（`delivery_id PRIMARY KEY`，`task_id UNIQUE` 及 `DEFERRABLE INITIALLY DEFERRED` 外键）、`review_tasks`、`review_outbox`。

- 并发冲突时 `INSERT ... ON CONFLICT DO NOTHING RETURNING` 返回 `sql.ErrNoRows`，随即在 `READ COMMITTED` 下回查已提交记录：
  - **指纹一致**：返回原 `task_id`，响应 `HTTP 200` 并附带 `Idempotency-Replayed: true`。
  - **指纹不一致**：返回 `HTTP 409 (delivery_conflict)`，拒绝同一 Delivery ID 篡改不同代码提交。
- 若 Redis 抢锁失败且数据库尚未查到已提交映射，说明前序请求正处于事务提交窗口，返回 `HTTP 409 (delivery_in_progress)`，提示调用方携带相同内容稍后重试。

### 2.4 故障窗口推演

| 故障场景 | 系统行为 | 重试结果 |
| :--- | :--- | :--- |
| HMAC 验签失败 | 立即返回 401，不占 Redis 锁、不写库 | 修正签名后正常入库 |
| 持锁后未提交即进程崩溃 | 无数据库记录；锁在 `IDEMPOTENCY_LOCK_TTL` 内拦截并发 | TTL 期间返回 `409 delivery_in_progress`，过期后可正常创建 |
| 写 `review_tasks` 或 `review_outbox` 失败 | 单事务整体回滚，defer 释放 Redis 锁 | 立即允许重试并新建 |
| 数据库提交成功但 HTTP 响应丢失 | 任务与 Outbox 已持久化 | 重试命中 `github_deliveries`，返回原 `task_id` |
| Redis 宕机或重启 | 自动降级至 PostgreSQL 主键唯一约束 | 依然严格保证只创建一份任务 |

---

## 3. Transactional Outbox 与 RabbitMQ 选型设计

### 3.1 为什么引入 Transactional Outbox

如果 API 在提交数据库后直接 `Publish` 到 RabbitMQ，存在无法消除的双写不一致：
- **先写库后发 MQ**：写库成功但发 MQ 失败或进程崩溃，任务永久滞留在 `pending` 状态（消息丢失）。
- **先发 MQ 后写库**：MQ 已消费但事务未提交或回滚，Worker 查不到任务或读到脏状态。

本系统将“任务创建”与“待投递事件（`review_outbox`）”绑定在同一 PostgreSQL 事务内提交，由独立 `cmd/relay` 进程异步轮询投递：
- `DispatchOne` 使用 `SELECT ... WHERE published_at IS NULL AND available_at <= clock_timestamp() ORDER BY available_at, id LIMIT 1 FOR UPDATE SKIP LOCKED` 锁定单条到期事件。
- 仅传递轻量任务载荷（`{"version":1,"task_id":"..."}`），避免大体积源码或 Diff 阻塞消息代理。
- 开启 RabbitMQ **Publisher Confirm**；确认落盘后才更新 `published_at = clock_timestamp()` 并提交事务。未确认则回滚，由下轮轮询自动重投（At-Least-Once 投递语义）。

### 3.2 队列拓扑与死信治理

- **主队列与死信队列（DLX/DLQ）**：所有队列声明为 Durable，消息设置 Persistent；畸形 JSON 载荷或指向不存在任务的孤儿消息通过 `Nack(requeue=false)` 路由至 DLQ，避免毒消息阻塞正常消费。
- **状态机驱动的幂等消费**：RabbitMQ 仅负责投递唤醒通知，任务执行权以数据库 `Claim` 原子状态转移为准。若重复投递到达时任务已进入终态或已被其他 Worker 领取，`Claim` 返回 `ErrStateConflict`，Worker 直接 `Ack` 消化冗余通知，避免无效 Nack 忙循环。

---

## 4. Worker 并发池、租约心跳与优雅停机

### 4.1 有界并发消费池与 Panic 隔离

`internal/worker/pool.go` 实现 `RunPool`：
- **并发与预取对齐**：RabbitMQ 通道配置 `Prefetch = WORKER_CONCURRENCY`（默认 4），与池内 Worker goroutine 数量一致，防止单节点无界堆积未确认消息。
- **Panic 恢复**：每条消息在 `runWithRecover` 边界内执行，捕获异常并打印堆栈后安全收敛协程，交由外层重建 AMQP 连接并让未 Ack 消息由 Broker 重新投递。
- **优雅排空（Graceful Drain）**：捕获 `SIGINT`/`SIGTERM` 后，立即调用 `client.Cancel(consumerTag)` 停止拉取新消息，并给予在途任务最长 `WORKER_DRAIN_TIMEOUT`（默认 30s）的独立执行上下文完成落库与 Ack；超时后再取消在途上下文强制收敛退出。

### 4.2 任务状态机与租约心跳续期

任务生命周期包含四种状态：`pending`、`running`、`completed`、`failed`。

```mermaid
stateDiagram-v2
    [*] --> pending: API 事务提交 (Task + Outbox)
    pending --> running: Worker Claim (attempts+1, 设置 lease_until)
    running --> running: StartLeaseHeartbeat (每 Lease/3 续租)
    running --> completed: 审查成功并写入 review_results
    running --> pending: 可重试错误 / Relay 回收过期租约 (attempts < 3, 写入延迟 Outbox)
    running --> failed: 不可重试错误 / 达到最大重试次数 (写入 dead Outbox)
    completed --> [*]
    failed --> [*]
```

- **租约心跳与止损取消（`StartLeaseHeartbeat`）**：领取任务后启动独立心跳协程，按 `Lease / 3` 周期调用 `RenewLease`。若因网络分区或长时间停顿导致租约已被 Relay 回收并被其他 Worker 接管，`RenewLease` 返回 `ErrStateConflict`，心跳协程立即触发 `cancel()` 终止当前 LLM 执行，防止“僵尸 Worker”继续发起收费调用或覆盖新 Attempt 的状态。
- **Attempt 隔离写回**：`Claim` 返回绑定当前 `attempt` 版本号的仓储视图，确保过期的旧 Attempt 无法覆盖终态结果，但允许补记已发生的调用账本（`FinishCall`）以保障费用审计完整性。
- **重试与退避边界**：基础设施类错误（上游超时、5xx、限流、租约过期）最多执行 3 次（含退避等待）；确定性业务错误（如 `token_budget`、`invalid_model_output`、`diff_limit`）直接进入终态 `failed`，不浪费重试预算。

---

## 5. 核心数据库 Schema 与原子指标快照

数据库迁移脚本内嵌于 `migrations/`（`001`–`006`），以强约束（`CHECK`、`FOREIGN KEY`、`UNIQUE`）在存储层守护数据不变量：

| 数据表 | 核心职责 | 关键约束与索引 |
| :--- | :--- | :--- |
| `review_tasks` | 任务主记录、GitHub 来源、不可变 Diff 快照、执行租约与尝试次数 | `status IN ('pending','running','completed','failed')`；`attempts BETWEEN 0 AND 3`；部分索引 `review_tasks_expired_idx (lease_until) WHERE status='running'` |
| `github_deliveries` | 入站 Webhook 永久幂等映射与来源指纹 | `PRIMARY KEY (delivery_id)`；`UNIQUE (task_id)`；延迟检查外键 `DEFERRABLE INITIALLY DEFERRED` |
| `review_outbox` | 事务性发件箱（调度事件与死信事件） | `UNIQUE (task_id, kind, generation)`；部分索引 `review_outbox_pending_idx (available_at, id) WHERE published_at IS NULL` |
| `review_results` | 任务终态聚合报告、汇总 Token 用量与优化决策快照（`optimization` JSONB） | `PRIMARY KEY (task_id)` 一对一关联；三项用量要么同时为 `NULL` 要么同时非负 |
| `review_issues` | 结构化代码问题明细（文件、行号、严重度、建议） | `UNIQUE (task_id, position)` 保证稳定输出顺序 |
| `review_calls` | 分块/分层级的 LLM 调用意图与完成事实账本（含成功结果缓存） | 复合主键 `PRIMARY KEY (task_id, attempt, chunk, tier)`；支持同块 `cheap` 初审与升级后 `flagship` 复审双记账 |

### 单查询 8-CTE 原子指标快照（`GET /api/metrics`）

为避免多表 `JOIN` 引发的行数膨胀（如 1 个任务关联多条 Issue 或多次 Call 导致重复求和）及跨请求快照漂移，管理端统计接口通过 `internal/repository/metrics.sql` 在单条包含 8 个 CTE 的 PostgreSQL 查询中原子聚合四个维度：
- `tasks`：全量任务计数及四态分布。
- `optimization`：基于已保存计划累计跳过文件数、`baseline` 与 `planned` 估算输入。
- `calls`：跨所有 Attempt、Chunk、Tier 汇总已知/未知用量笔数、实际 Token、高精度十进制总费用，以及全量已知任务的每任务均值。
- `routing`：按 `(task_id, attempt, chunk)` 聚合启用路由后的分块单元，计算普通模型初始命中率、未升级消化率、直达旗舰数、升级率以及 `cheap`/`flagship` 双层级的独立失败率、Token 与费用。

---

## 6. 安全边界与嵌入式 Web 工作台

1. **双端口网络隔离**：管理端（`:8091`）默认仅绑定 `127.0.0.1` 并支持可选 `ADMIN_API_TOKEN` Bearer 鉴权；公网暴露仅转发 Webhook 端口（`:8092`），该端口不注册任何 UI、历史查询或指标路由（访问均返回 `404`）。
2. **Webhook 入站防护**：使用 `http.MaxBytesReader` 强制限制 1 MiB 请求体（不信任 `Content-Length`），对原始字节流做常量时间 HMAC-SHA256 验签，并校验仓库白名单 `GITHUB_ALLOWED_REPOS`。
3. **出站安全策略**：LLM 与 GitHub 客户端均强制校验 HTTPS（HTTP 仅放行 loopback 本机测试），显式禁用 HTTP 重定向（`http.ErrUseLastResponse`）防止 API Key 或源代码被重定向泄露；日志严格脱敏，不输出密钥、源码或完整上游错误体。
4. **PR 行级评论回写与降级**：开启 `GITHUB_POST_REVIEW_ENABLED=true` 时，Worker 将已完成的 PR 审查意见按文件与新增行号回写为 GitHub PR Review Comments；当行号上下文导致 GitHub 返回 `HTTP 422` 时，自动降级为 PR 汇总评论。
5. **零依赖嵌入式前端与 CSP**：`web/index.html` 通过 `//go:embed` 编译进 `server` 二进制，无需 Node.js 构建链或外部 CDN；服务端按嵌入脚本/样式的 SHA-256 哈希动态签发 `Content-Security-Policy` 响应头，所有用户输入与模型输出均通过 DOM 文本节点渲染以杜绝 XSS。
