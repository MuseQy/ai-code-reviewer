package model

import "context"

const (
	ModelTierCheap    = "cheap"
	ModelTierFlagship = "flagship"
)

// RoutingDecision 记录一次任务的模型分级路由决策与升级结果。
type RoutingDecision struct {
	Enabled          bool     `json:"enabled"`
	PolicyVersion    string   `json:"policy_version"`
	InitialTier      string   `json:"initial_tier"`                // cheap / flagship
	FinalTier        string   `json:"final_tier"`                  // cheap / flagship
	Escalated        bool     `json:"escalated"`                   // 是否从 cheap 自动升级到 flagship
	EscalationReason string   `json:"escalation_reason,omitempty"` // invalid_model_output / high_severity_issue
	Reasons          []string `json:"reasons"`                     // 命中规则，便于审计和调优阈值
	CheapModel       string   `json:"cheap_model,omitempty"`
	FlagshipModel    string   `json:"flagship_model,omitempty"`
}

// Optimization 是一次成功任务的计划摘要；Estimated 字段永远不是供应商账单。
type Optimization struct {
	Agent             *AgentMetrics     `json:"agent,omitempty"`
	Retrieval         *RetrievalMetrics `json:"retrieval,omitempty"`
	ContextWindow     int               `json:"context_window"`
	OutputLimit       int               `json:"output_limit"`
	SafetyMargin      int               `json:"safety_margin"`
	MaxChunks         int               `json:"max_chunks"`
	MaxTotalPrompt    int               `json:"max_total_prompt"`
	PolicyVersion     string            `json:"policy_version"`
	Estimator         string            `json:"estimator"`
	BaselineEstimated int               `json:"baseline_estimated_prompt_tokens"`
	FilteredEstimated int               `json:"filtered_estimated_prompt_tokens"`
	PlannedEstimated  int               `json:"planned_estimated_prompt_tokens"`
	ChunkCount        int               `json:"chunk_count"`
	Skipped           []SkippedFile     `json:"skipped"`
	CostUSD           *string           `json:"estimated_cost_usd"`
	Routing           *RoutingDecision  `json:"routing,omitempty"`
}

// ContextRef 用于审计选中的证据。持久化元数据中不包含片段正文。
type ContextRef struct {
	Path   string `json:"path"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
	Chunk  int    `json:"chunk"`
}

type CodeSnippet struct {
	ContextRef
	Code string `json:"code"`
}

type RetrievalMetrics struct {
	Status          string       `json:"status"`
	HeadSHA         string       `json:"head_sha,omitempty"`
	IndexedFiles    int          `json:"indexed_files"`
	Partial         bool         `json:"partial"`
	Candidates      int          `json:"candidates"`
	EstimatedTokens int          `json:"estimated_tokens"`
	Selected        []ContextRef `json:"selected"`
}

// Pricing 是调用时的价格快照。字符串保留十进制精度；不内置会过时的价格。
type Pricing struct {
	Model            string `json:"model"`
	Version          string `json:"version"`
	InputPerMillion  string `json:"input_usd_per_million"`
	OutputPerMillion string `json:"output_usd_per_million"`
}

// CallRecord 记录一次分块调用意图。started 只说明意图已落库，不能证明供应商收到请求。
// 进程崩溃时仍保留 started；未知用量不能填 0，也不能当作免费调用。
type CallRecord struct {
	TaskID           string         `json:"task_id"`
	Attempt          int            `json:"attempt"`
	Chunk            int            `json:"chunk"`
	Tier             string         `json:"tier,omitempty"`              // cheap / flagship / ""（未启用路由）
	Escalated        bool           `json:"escalated,omitempty"`         // 该 cheap 调用是否触发了升级
	EscalatedFrom    string         `json:"escalated_from,omitempty"`    // 升级后调用记录来源层级
	EscalationReason string         `json:"escalation_reason,omitempty"` // invalid_model_output / high_severity_issue
	Status           string         `json:"status"`                      // started / succeeded / failed
	EstimatedPrompt  int            `json:"estimated_prompt_tokens"`
	InputSHA256      string         `json:"input_sha256"`
	PolicyVersion    string         `json:"policy_version"`
	Estimator        string         `json:"estimator"`
	OutputLimit      int            `json:"output_limit"`
	Pricing          Pricing        `json:"pricing"`
	Metadata         ReviewMetadata `json:"metadata"`
	CostUSD          *string        `json:"estimated_cost_usd"`
	CachedResult     *ReviewResult  `json:"cached_result,omitempty"` // 成功分块的已校验审查结果，供任务重试时复用，避免重复调用 LLM 计费。
}

// CallRecorder 是小接口：Runner 编排调用，仓库负责如何持久化。
type CallRecorder interface {
	BeginCall(context.Context, CallRecord) error
	FinishCall(context.Context, CallRecord) error
}

// CallCacheReader 是可选扩展接口：任务重试时按输入指纹复用同任务已成功的分块结果，避免重复烧钱。
type CallCacheReader interface {
	FindSucceededCall(ctx context.Context, taskID, inputSHA256, tier, policyVersion, promptVersion string) (CallRecord, bool, error)
}
