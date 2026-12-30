# PR 审查 Agent

Worker 将当前分块的 Diff 和可用只读工具发给模型。模型可以直接提交报告，也可以返回一组 `tool_calls`。Worker 校验调用、执行只读查询，用匹配的 `tool_call_id` 回传结构化结果，再请求模型。每个分块和模型层级使用独立的消息历史，同时共享任务内的工具次数与 Token 预算。

## 启用

先按 [README](../README.md) 完成数据库迁移（包含 `007_writeback_and_history_idx.sql`）、API、Relay、Worker 和 GitHub Webhook 配置。将下面的环境变量传给 Worker 后重启（Go 进程不会自动加载 `.env`）：

```dotenv
REVIEW_MODE=openai-compatible
LLM_ROUTING_ENABLED=false
AGENT_ENABLED=true
AGENT_MAX_ROUNDS=4
AGENT_MAX_TOOL_CALLS=6
AGENT_MAX_TOKENS=100000
REPO_CONTEXT_TOKENS=0
REPO_CONTEXT_MAX_FILES=48
REPO_CONTEXT_TIMEOUT=8s
GITHUB_POST_REVIEW_ENABLED=false
```

- **单模型**：配置 `LLM_BASE_URL`、`LLM_MODEL` 和 `LLM_API_KEY`。所选端点须支持非流式 Chat Completions、原生 function tools、`finish_reason=tool_calls` 和 `role=tool`。工具轮省略 `response_format`，模型直接完成时允许仅包裹单个 JSON 对象的一层 Markdown 代码围栏，但仍拒绝围栏外解释文字、多对象、未知字段及非法行号；禁用工具的收尾轮沿用配置的 `LLM_RESPONSE_FORMAT`。
- **双模型分级路由**：两端都须支持上述协议。升级沿用风险策略，旗舰模型独立审查并按自身输出上限重新预留额度，工具查询范围和调用次数在本次尝试内共享；若存在普通 → 旗舰升级路径，会自动从 `AGENT_MAX_TOOL_CALLS` 中为旗舰层保底预留 `AGENT_ESCALATION_TOOL_CALLS` 次工具额度（普通层不可耗尽该保底配额，旗舰层同时可复用普通层未用完的剩余额度），避免升级后因 `tool_limit` 丢失跨文件查证能力；不同层级的输出上限按精确预扣金额成对释放。
- **适用范围**：仅为 GitHub `pull_request` 任务开启。手动提交和 `push` 沿用原有流程；全部过滤的 PR 零调用；演示模式与 `AGENT_ENABLED=true` 同时配置时 Worker 会拒绝启动。
- **与静态预检索协同**：`REPO_CONTEXT_TOKENS=0` 关闭预先插入的静态片段，直到首次查询 Go 代码才惰性加载固定提交索引。设为正数可同时开启静态检索，两者在单次尝试中共用快照，且静态片段受 `AGENT_MAX_TOKENS` 约束，不会挤爆 Agent 基础预算。
- **数据与权限边界**：启用前确认允许将 PR、相关未改动 Go 源码和同 PR 历史摘要发给所配置的模型供应商。建议先在个人测试仓库关闭或演练回写，确认输出后再开启 `GITHUB_POST_REVIEW_ENABLED=true`（Relay 进程同样开启该配置即可承担异步回写补发）。

## 工具可见范围（7 个只读工具）

| 工具 | 参数示例 | 返回范围 |
| --- | --- | --- |
| `get_file` | `{"path":"internal/service/review.go","start_line":1,"max_lines":40}` | 读取当前提交的 Go 文件（含对未预加载文件的受限按需补查，单任务最多 8 个），支持 `start_line`、`max_lines`（1..40），超长时返回 `truncated` 与 `next_line` |
| `get_function` | `{"symbol":"Average"}` | 按函数名或 `Type.Method` 查函数定义，可用 `path` 限定，最多两处（含紧邻简短注释） |
| `get_symbol` | `{"symbol":"Service"}` | 查函数、结构体、接口、类型、常量或变量定义（含 `type`/`const`/`var` 关键字及多变量声明），可用 `path` 限定，最多两处 |
| `find_references` | `{"symbol":"Complete","path":"internal/repository/postgres.go"}` | Go AST 引用候选（支持结构体字段、常见局部变量/构造函数与接口方法匹配），`path` 可选，限定定义文件，最多五处 |
| `search_code` | `{"query":"\treturn divide("}` | 区分大小写的字面量匹配（允许查询词含 Tab），可选 `path`，最多五行 |
| `get_diff` | `{}` 或 `{"path":"divide.go","start_line":1,"max_lines":40}` | 列出过滤后的 PR 文件或分段读取 patch，超长返回 `truncated` 与 `next_line` |
| `get_review_history` | `{}` | 本任务创建前已完成、同仓库同 PR、不同 head 的最近一份审查摘要，最多 800 字符（已建部分函数索引加速） |

GitHub 客户端从事件固定的 `head_sha` 读取 commit、tree、可选 `go.mod` 与 blob，并逐一验证 SHA-1 对象哈希。默认预加载最多 48 个常规 Go 文件（`REPO_CONTEXT_MAX_FILES` 可配 1..64，单文件 ≤128 KiB），按 `go.mod` 模块路径识别仓内导入，并在同目录、导入包与兄弟/调用方目录之间均衡分配名额；同时保留已验真的同提交 Tree 清单，支持 `get_file` 在同任务内受限按需补查未预加载的合规文件并复用缓存。所有工具结果均关闭 HTML 转义并按最终 JSON 长度（≤4096 字节）自适应裁剪，避免因转义膨胀丢失整段证据。

仓库、提交、PR 编号、任务 ID 和网络地址均由服务端绑定。模型不能指定任意 URL、执行命令、读取本机路径或写入仓库。最终报告由本地解析器校验，问题只能落在原始分块的新增行上。

## 成本、取消与终止条件

| 设置 | 默认值 | 作用 |
| --- | --- | --- |
| `AGENT_MAX_ROUNDS` | 4 | 每块每层 2–8 轮，最后一轮关闭工具 |
| `AGENT_MAX_TOOL_CALLS` | 6 | 每次任务尝试共享 1–32 次，非法请求也占额度，超额调用返回 `tool_limit` |
| `AGENT_ESCALATION_TOOL_CALLS` | 自动 `min(4, 上限/2)` | 开启双模型普通 → 旗舰升级时，从总上限内为升级后的旗舰层保底预留的工具次数（范围 `0..上限-1`，仅存在升级路径时生效） |
| `AGENT_MAX_TOKENS` | 100000 | 每次尝试累计估算输入与输出上限之和，范围 1–4000000 |
| `TOKEN_MAX_TOTAL_PROMPT` | 100000 | 同时约束多轮累计估算输入，包含工具定义和重复发送的历史 |
| `REPO_CONTEXT_MAX_FILES` | 48 | 单次固定提交预加载 Go 文件上限，范围 1–64 |
| `REPO_CONTEXT_TIMEOUT` | 8s | 获取与构建 Go 索引的时间预算 |
| `LLM_TIMEOUT` / `TASK_TIMEOUT` | 45s / 180s | 单次 HTTP 请求与整次任务时限，租约丢失或兄弟分块失败时立即取消在途查询 |

规划时先为所有分块预留一次生成报告的额度。每个工具轮都会把当前层级剩余工具次数与可调工具轮数实时注入系统指令（预算感知提示），引导模型避免重复查已有上下文并克制单轮发散。剩余预算不足、上下文窗口不足或工具次数用完时，原子结算预留差额并尝试带完整证据收尾；若工具对话仍放不下，则整段丢弃工具对话退回原始分块并记录 `dropped_context`（保持 `tool_call_id` 协议严格配对）。运行中升级超预算会返回 `token_budget` 并明确提示账本中可能已有调用。

## PR 回写可靠性与过期保护

开启 `GITHUB_POST_REVIEW_ENABLED=true` 时，Worker 完成 PR 审查会在 `Complete` 同事务中原子登记 `writeback_status='pending'`，随后立即尝试一次回写：

- **最新 Head 校验**：回写前先请求 PR 当前最新 `head.sha`；若 PR 已经推进到更新提交，则将本任务回写标记为 `stale` 并跳过自动发评，防止旧提交的慢审查（特别是降级为汇总评论时）污染新版本讨论。
- **幂等去重标记**：评论正文末尾嵌入隐形标记 `<!-- ai-code-reviewer:task=<id>:head=<sha> -->`，重试前检查既有 Review/Issue 评论，避免崩溃恢复或网络超时造成重复评论。
- **Relay 异步补发**：若 Worker 首次回写遇临时网络/5xx/429 错误，状态保持 `pending` 并按指数退避调度；`cmd/relay` 定时通过 `FOR UPDATE SKIP LOCKED` 补发，全程**不再重新调用大模型**。

## 查看与验证

工作台任务详情中的「PR Agent · 工具调用」与「GitHub 来源与变更快照」展示本次尝试的统计、各层级账本明细、逐轮工具轨迹及 PR 回写状态；也可通过 `GET /reviews/{id}` 查询。

- `result.metadata.optimization.agent` 统计本次执行的模型轮数、工具次数、输入估算、输出预留和复用块数。
- `calls[].metadata.agent.rounds` 仅保存每轮的估算、供应商用量、工具状态和首次命中位置；工具对话正文、原始参数、源码回包与中间推理文本均不落库。
- `writeback_status`、`writeback_attempts`、`writeback_error` 记录 PR 回写生命周期（`pending` / `posted` / `stale` / `failed`）。

以下命令使用本机模拟的 GitHub 与模型端点：

```bash
go test -count=1 -v ./internal/tokenreview -run '^TestPRAgentCrossFileReview$'
go test -count=1 -v ./integration -run '^TestPRAgentWebhookToReviewComment$|^TestPRWritebackRecoveryDedupAndStaleHead$'
```
