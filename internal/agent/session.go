// Package agent defines the permissions and shared execution limits of a single PR review.
package agent

import (
	"fmt"
	"sync"

	"ai-code-reviewer/internal/model"
)

type Options struct {
	Enabled         bool
	MaxRounds       int // 每个分块、每个模型层级，含最终一轮
	MaxTools        int // 所有分块和层级共享的总工具上限
	EscalationTools int // 双模型升级时从 MaxTools 中为旗舰层保底预留的工具次数（0 表示不预留）
	MaxTokens       int // 估算输入 + 每轮输出上限
}

func (o Options) Validate() error {
	if o.MaxRounds < 2 || o.MaxRounds > 8 ||
		o.MaxTools < 1 || o.MaxTools > 32 || o.MaxTokens < 1 || o.MaxTokens > 4000000 {
		return fmt.Errorf("AGENT_MAX_ROUNDS 取 2..8，AGENT_MAX_TOOL_CALLS 取 1..32，AGENT_MAX_TOKENS 取 1..4000000")
	}
	if o.EscalationTools < 0 || o.EscalationTools >= o.MaxTools {
		return fmt.Errorf("AGENT_ESCALATION_TOOL_CALLS 取 0..AGENT_MAX_TOOL_CALLS-1")
	}
	return nil
}

// Session 只在一次任务尝试内共享。每个分块保留一次普通报告的预算，
// 避免先运行的分块把其他分块的预算消耗完。升级到另一层模型需重新预留。
type Session struct {
	Options                Options
	Tools                  Tools
	Estimator              string
	Window                 int // 已扣除安全余量和最大输出
	mu                     sync.Mutex
	promptLeft, tokensLeft int
	escalationReserve      int // 本次尝试实际生效的旗舰升级保底工具配额（仅可能升级时 > 0）
	escalatedTools         int // 已由升级后旗舰层消耗的工具次数
	metrics                model.AgentMetrics
}

func NewSession(o Options, tools Tools, plan model.Optimization) (*Session, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	s := &Session{
		Options: o, Tools: tools, Estimator: plan.Estimator,
		Window:     plan.ContextWindow - plan.SafetyMargin - plan.OutputLimit,
		promptLeft: plan.MaxTotalPrompt, tokensLeft: o.MaxTokens,
		metrics: model.AgentMetrics{MaxTokens: o.MaxTokens, MaxTools: o.MaxTools},
	}
	if !s.Reserve(plan.PlannedEstimated, plan.ChunkCount*plan.OutputLimit) {
		return nil, model.ErrTokenBudget
	}
	return s, nil
}

func (s *Session) Reserve(prompt, output int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prompt < 0 || output < 0 || prompt > s.promptLeft || prompt+output > s.tokensLeft {
		return false
	}
	s.promptLeft -= prompt
	s.tokensLeft -= prompt + output
	return true
}

func (s *Session) Release(prompt, output int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prompt < 0 || output < 0 {
		return
	}
	s.promptLeft += prompt
	s.tokensLeft += prompt + output
}

// AdjustReserve 原子地把已持有的预留 (oldPrompt, oldOutput) 替换为 (newPrompt, newOutput)。
// 余额不足时保持原预留不变并返回 false。
func (s *Session) AdjustReserve(oldPrompt, oldOutput, newPrompt, newOutput int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldPrompt < 0 || oldOutput < 0 || newPrompt < 0 || newOutput < 0 {
		return false
	}
	dp := newPrompt - oldPrompt
	dt := (newPrompt + newOutput) - (oldPrompt + oldOutput)
	if dp > s.promptLeft || dt > s.tokensLeft {
		return false
	}
	s.promptLeft -= dp
	s.tokensLeft -= dt
	return true
}

// Remaining 返回当前剩余的输入预算与总预算，主要用于测试校验预留与释放是否守恒。
func (s *Session) Remaining() (promptLeft, tokensLeft int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.promptLeft, s.tokensLeft
}

func (s *Session) RecordRound(prompt, output int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics.Rounds++
	s.metrics.EstimatedPrompt += prompt
	s.metrics.ReservedOutput += output
}

// EnableEscalationReserve 在存在普通 -> 旗舰升级路径时激活旗舰保底工具预留；
// 仅普通层受 MaxTools - EscalationTools 约束，升级后的旗舰层可使用全部剩余额度。
func (s *Session) EnableEscalationReserve() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Options.EscalationTools > 0 && s.Options.EscalationTools < s.Options.MaxTools {
		s.escalationReserve = s.Options.EscalationTools
		s.metrics.EscalationTools = s.escalationReserve
	}
}

func (s *Session) remainingToolsLocked(escalated bool) int {
	totalLeft := s.Options.MaxTools - s.metrics.ToolCalls
	if totalLeft <= 0 {
		return 0
	}
	if escalated || s.escalationReserve <= 0 {
		return totalLeft
	}
	reservedLeft := s.escalationReserve - s.escalatedTools
	if reservedLeft < 0 {
		reservedLeft = 0
	}
	avail := totalLeft - reservedLeft
	if avail < 0 {
		return 0
	}
	return avail
}

func (s *Session) canTakeLocked(escalated bool) bool {
	return s.remainingToolsLocked(escalated) > 0
}

// RemainingToolsFor 返回当前层级（普通或升级旗舰）此刻可用的剩余工具调用次数，用于动态注入预算感知提示。
func (s *Session) RemainingToolsFor(escalated bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remainingToolsLocked(escalated)
}

func (s *Session) ToolsRemaining() bool {
	return s.ToolsRemainingFor(false)
}

func (s *Session) ToolsRemainingFor(escalated bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canTakeLocked(escalated)
}

// 并行返回的一批调用也逐个占用额度。非法工具和非法参数同样计数。
func (s *Session) TakeTool() bool {
	return s.TakeToolFor(false)
}

func (s *Session) TakeToolFor(escalated bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.canTakeLocked(escalated) {
		return false
	}
	s.metrics.ToolCalls++
	if escalated {
		s.escalatedTools++
	}
	return true
}

func (s *Session) Metrics() model.AgentMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metrics
}
