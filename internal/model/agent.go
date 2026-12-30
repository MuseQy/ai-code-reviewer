package model

// AgentTrace 属于一次分块、一个模型层级。只保存计量与工具命中位置，
// 不记录参数、工具正文、模型中间文本或供应商返回的调用 ID。
type AgentTrace struct {
	Rounds []AgentRound `json:"rounds"`
	Stop   string       `json:"stop"`
	// 预算不足以重放工具对话时，仅用原始分块生成最终报告。
	DroppedContext bool `json:"dropped_context,omitempty"`
}

type AgentRound struct {
	EstimatedPrompt int         `json:"estimated_prompt_tokens"`
	Usage           *TokenUsage `json:"usage"`
	Tools           []ToolEvent `json:"tools,omitempty"`
}

type ToolEvent struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Partial bool   `json:"partial,omitempty"`
}

// AgentMetrics 汇总本次执行的实际请求，不把断点复用算作新的调用。
type AgentMetrics struct {
	Rounds          int `json:"rounds"`
	ToolCalls       int `json:"tool_calls"`
	EstimatedPrompt int `json:"estimated_prompt_tokens"`
	ReservedOutput  int `json:"reserved_output_tokens"`
	MaxTokens       int `json:"max_tokens"`
	MaxTools        int `json:"max_tools"`
	EscalationTools int `json:"escalation_reserved_tools,omitempty"`
	CachedChunks    int `json:"cached_chunks"`
}

type PreviousReview struct {
	HeadSHA string `json:"head_sha"`
	Summary string `json:"summary"`
}
