// Package model 定义业务数据，不依赖 HTTP、数据库或具体大模型供应商。
package model

import (
	"errors"
	"time"
)

// 异步生命周期可 running → pending 重试；completed/failed 是终态，completed 不表示代码没有问题。
const (
	StatusPending   = "pending"   // 输入已经保存，尚未领取执行权。
	StatusRunning   = "running"   // 已领取任务，正在审查或保存结果。
	StatusCompleted = "completed" // 报告和完成状态已一同提交。
	StatusFailed    = "failed"    // 失败分类已保存，可按 ID 查询。
)

// 各层通过 errors.Is 识别错误类别，不需要用字符串匹配来猜测错误原因。
var (
	ErrTokenBudget        = errors.New("token budget exceeded")         // 规划失败，尚未调用模型，不自动重试。
	ErrRuntimeTokenBudget = errors.New("runtime token budget exceeded") // 运行中（如升级复审）超出累计 Token 预算，账本中可能已有调用。
	ErrStateConflict      = errors.New("review state conflict")         // 当前状态不允许该操作。
	ErrPersistence        = errors.New("review persistence failed")     // 数据库操作失败，不代表事务一定未提交。
	ErrNotFound           = errors.New("review not found")              // 查询的 ID 不存在。
	ErrInvalidInput       = errors.New("invalid review input")          // 用户输入未满足业务规则。
	ErrAlreadyExists      = errors.New("review already exists")         // 相同 ID 不允许覆盖。
	ErrUpstream           = errors.New("LLM request failed")            // 大模型网络错误或 HTTP 失败。
	ErrUpstreamBusy       = errors.New("LLM rate limited")              // 大模型返回 429；不代表本服务已经有限流器。
	ErrInvalidResult      = errors.New("invalid LLM result")            // 输出不是符合约定的完整审查结果。
)

// ReviewInput 是业务输入；不携带 HTTP 头、API Key 或数据库连接等细节。
type ReviewInput struct {
	// 仅在分块后由 Runner 添加。参与输入指纹，不写回原始变更快照。
	Context  []CodeSnippet `json:"repository_context,omitempty"`
	Source   *GitHubSource // nil 表示手动代码；非 nil 表示先按固定 SHA 获取变更。
	Changes  *ChangeSet    // Process 内获取并保存后传给 Reviewer，HTTP 不能直接指定。
	Repo     string        // 可选仓库标签，手动入口只是标签，Webhook 来源见 Source。
	CommitID string        // 可选提交标签，不参与幂等去重。
	File     string        // 可选文件标签，不读取此本机路径。
	Language string        // 可选语言，Service 默认成 go。
	Code     string        // 手动原始代码；GitHub 任务为空字符串，实际输入在 Changes；永远不执行它。
}

// Issue 是待人工确认的问题；手动输入行号相对于 code；Diff 行号相对于新文件，从 1 开始。
type Issue struct {
	File       string `json:"file,omitempty"` // Diff 必填，与 changes.files.path 相同；手动输入可省略。
	Severity   string `json:"severity"`       // high / medium / low。
	Line       int    `json:"line"`           // 手动输入为 code 行号；Diff 输入为 file 指向的新文件行号。
	Message    string `json:"message"`        // 问题是什么、在什么条件下发生。
	Suggestion string `json:"suggestion"`     // 修复建议；不会自动应用到代码。
}

// TokenUsage 只保存供应商报告的数值，不用代码长度猜测，也不伪造费用。
type TokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`     // 输入用量，包含指令、代码等。
	CompletionTokens int `json:"completion_tokens"` // 输出用量，按供应商定义可能包含推理 Token。
	TotalTokens      int `json:"total_tokens"`      // 供应商报告的总量。
}

// ReviewMetadata 由本地适配器生成，模型的文本内容不能自行指定这些字段。
type ReviewMetadata struct {
	Agent         *AgentTrace   `json:"agent,omitempty"`
	Optimization  *Optimization `json:"optimization,omitempty"` // 过滤、分块、路由决策与 Token 估算结果。
	Provider      string        `json:"provider"`               // demo 或 openai-compatible。
	Model         string        `json:"model"`                  // 响应中的模型名；缺失时用请求配置的模型名。
	PromptVersion string        `json:"prompt_version"`         // 方便将来比较不同 Prompt 或构造缓存键。
	LatencyMS     int64         `json:"latency_ms"`             // 审查器耗时，不含入站解析和仓库存取。
	Usage         *TokenUsage   `json:"usage"`                  // nil 编码成 null，表示未知/不适用，不是零消耗。
}

// ReviewResult 是业务层统一结果，屏蔽供应商的 choices、message 等协议细节。
type ReviewResult struct {
	Summary  string         `json:"summary"`  // 审查总结。
	Issues   []Issue        `json:"issues"`   // 可变长度列表；无问题时输出 []。
	Metadata ReviewMetadata `json:"metadata"` // 实际执行来源和用量。
}

// Review 是任务表、报告表和问题明细表组装出的完整查询视图。
type Review struct {
	Calls             []CallRecord  `json:"calls,omitempty"`              // 包含失败尝试的调用事实；查询不再调用模型。
	Replayed          bool          `json:"-"`                            // 仅本次接收响应使用；不是数据库中的任务状态。
	Attempts          int           `json:"attempts"`                     // 已领取的执行次数；首次成功为 1，最多 3。
	LeaseUntil        *time.Time    `json:"lease_until"`                  // running 的执行权截止时间；其他状态通常为 null。
	NextAttemptAt     time.Time     `json:"next_attempt_at"`              // pending 任务的最早可执行时间。
	LastErrorCode     string        `json:"last_error_code"`              // 最近一次失败，可在重试尚未结束时排查。
	WritebackStatus   string        `json:"writeback_status,omitempty"`   // pending / posted / stale / failed / ""
	WritebackAttempts int           `json:"writeback_attempts,omitempty"` // 已尝试回写 GitHub PR 评论次数。
	WritebackError    string        `json:"writeback_error,omitempty"`    // 最近一次回写失败或过期类别。
	Source            *GitHubSource `json:"source"`                       // 原始事件的必要字段；手动输入为 null。
	Changes           *ChangeSet    `json:"changes"`                      // 已获取的 Diff 快照；获取失败前为 null。
	Repo              string        `json:"repo"`                         // 未填写时为空字符串。
	CommitID          string        `json:"commit_id"`                    // 用户提供的提交标签。
	File              string        `json:"file"`                         // 手动单片段文件标签；GitHub 多文件信息在 Changes 与 Issue.File。
	Error             *Failure      `json:"error"`                        // 仅 failed 有值；不保存上游原始错误。
	UpdatedAt         time.Time     `json:"updated_at"`                   // 最近状态更新时间，由 PostgreSQL 生成。
	ID                string        `json:"id"`                           // 服务器生成，用于 GET 查询。
	Language          string        `json:"language"`                     // Service 规范化后的语言名。
	Code              string        `json:"code"`                         // 保留用户原始输入，便于对照行号。
	Status            string        `json:"status"`                       // pending/running/completed/failed。
	Result            *ReviewResult `json:"result"`                       // 未成功时为 nil，JSON 为 null。
	CreatedAt         time.Time     `json:"created_at"`                   // 记录本次任务开始的时间，使用 UTC。
}

// Failure 是可公开、可存储的失败描述，与 Go 的 error 接口不同。
type Failure struct {
	Code    string `json:"code"`    // 稳定类别，供程序识别。
	Message string `json:"message"` // 固定安全文案，供人阅读。
}

// TaskError 让同步 POST 失败时仍然返回已确认创建的任务 ID。
type TaskError struct {
	TaskID string // 已持久化的 ID。
	Err    error  // 被包装的错误类别。
}

func (e *TaskError) Error() string { return e.Err.Error() } // 满足 error 接口。
func (e *TaskError) Unwrap() error { return e.Err }         // errors.Is/As 可以检查内层错误。

// ListOptions 不携带 URL 或 SQL，其他入口也能复用业务分页规则。
type ListOptions struct {
	Status string // 空字符串查询所有状态。
	Limit  int    // 每页大小，默认 20，最多 100。
	Offset int    // 跳过条数，允许 0..10000。
}

// ReviewSummary 避免在历史列表读取完整代码和全部问题。
type ReviewSummary struct {
	ID        string    `json:"id"`         // 用于详情查询。
	Language  string    `json:"language"`   // 规范化语言名。
	Repo      string    `json:"repo"`       // 仓库标签。
	CommitID  string    `json:"commit_id"`  // 提交标签。
	File      string    `json:"file"`       // 文件标签。
	Status    string    `json:"status"`     // 当前状态。
	Summary   *string   `json:"summary"`    // 未生成报告时为 null。
	Error     *Failure  `json:"error"`      // 失败描述或 null。
	CreatedAt time.Time `json:"created_at"` // 列表主排序字段。
	UpdatedAt time.Time `json:"updated_at"` // 最近更新时间。
}

// ReviewPage 多取一条判定下一页，不需要 COUNT 全表。
type ReviewPage struct {
	Items   []ReviewSummary `json:"items"`    // 空结果返回 []。
	Limit   int             `json:"limit"`    // 实际分页大小。
	Offset  int             `json:"offset"`   // 本页跳过条数。
	HasMore bool            `json:"has_more"` // 下一页用 offset + limit。
}
