package model

// DashboardMetrics is a single PostgreSQL snapshot. Pointer fields encode SQL NULL as JSON null.
type DashboardMetrics struct {
	Tasks        TaskCounts         `json:"tasks"`
	Optimization OptimizationTotals `json:"optimization"`
	Calls        CallTotals         `json:"calls"`
	Routing      RoutingMetrics     `json:"routing"`
}

type TaskCounts struct {
	Total     int64 `json:"total"`
	Pending   int64 `json:"pending"`
	Running   int64 `json:"running"`
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
}

type OptimizationTotals struct {
	ReportsWithPlan   int64  `json:"reports_with_plan"`
	SkippedFiles      int64  `json:"skipped_files"`
	BaselineEstimated *int64 `json:"baseline_estimated_prompt_tokens"`
	PlannedEstimated  *int64 `json:"planned_estimated_prompt_tokens"`
}

type CallTotals struct {
	TotalCalls             int64    `json:"total_calls"`
	KnownUsageCalls        int64    `json:"known_usage_calls"`
	UnknownUsageCalls      int64    `json:"unknown_usage_calls"`
	PromptTokens           *int64   `json:"prompt_tokens"`
	CompletionTokens       *int64   `json:"completion_tokens"`
	TotalTokens            *int64   `json:"total_tokens"`
	KnownCostCalls         int64    `json:"known_cost_calls"`
	EstimatedCostUSD       *string  `json:"estimated_cost_usd"` // Exact decimal from PostgreSQL.
	TasksWithCompleteUsage int64    `json:"tasks_with_complete_usage"`
	MeanKnownTokensPerTask *float64 `json:"mean_known_tokens_per_task"`
}

// RoutingMetrics 汇总分级路由的命中率、升级率以及便宜/旗舰各自调用与费用指标。
type RoutingMetrics struct {
	RoutedUnits    int64       `json:"routed_units"`     // 启用路由后的独立执行分块数（task_id, attempt, chunk）
	CheapInitial   int64       `json:"cheap_initial"`    // 初始命中普通模型的分块数
	CheapFinal     int64       `json:"cheap_final"`      // 最终留在普通模型（未升级）的分块数
	FlagshipDirect int64       `json:"flagship_direct"`  // 初始即直达旗舰模型的分块数
	EscalatedUnits int64       `json:"escalated_units"`  // 从普通模型升级到旗舰模型的分块数
	CheapHitRate   *float64    `json:"cheap_hit_rate"`   // 普通模型初始命中率 (%) = cheap_initial / routed_units * 100
	CheapFinalRate *float64    `json:"cheap_final_rate"` // 普通模型最终消化率 (%) = cheap_final / routed_units * 100
	EscalationRate *float64    `json:"escalation_rate"`  // 升级率 (%) = escalated_units / cheap_initial * 100
	Cheap          TierMetrics `json:"cheap"`            // 普通模型（Tier 1）统计
	Flagship       TierMetrics `json:"flagship"`         // 旗舰模型（Tier 2）统计
}

type TierMetrics struct {
	TotalCalls       int64    `json:"total_calls"`
	SucceededCalls   int64    `json:"succeeded_calls"`
	FailedCalls      int64    `json:"failed_calls"`
	FailureRate      *float64 `json:"failure_rate"` // 失败率 (%) = failed / (succeeded + failed) * 100
	KnownUsageCalls  int64    `json:"known_usage_calls"`
	PromptTokens     *int64   `json:"prompt_tokens"`
	CompletionTokens *int64   `json:"completion_tokens"`
	TotalTokens      *int64   `json:"total_tokens"`
	KnownCostCalls   int64    `json:"known_cost_calls"`
	EstimatedCostUSD *string  `json:"estimated_cost_usd"` // Exact decimal from PostgreSQL.
}
