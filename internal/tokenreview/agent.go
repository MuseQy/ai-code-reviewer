package tokenreview

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
)

type agentReviewer interface {
	ReviewAgent(context.Context, model.ReviewInput, *agent.Session, int, int, bool) (model.ReviewResult, error)
}

type historyReader interface {
	PreviousReview(context.Context, string) (*model.PreviousReview, error)
}

func (r *Runner) newAgent(ctx context.Context, plan *Plan, load indexLoader, taskID string, sink model.CallRecorder, canEscalate bool) (*agent.Session, error) {
	in := plan.FilteredInput
	if !r.Agent.Enabled || in.Source == nil || in.Source.Event != "pull_request" || in.Changes == nil {
		return nil, nil
	}
	if err := in.Source.Validate(); err != nil {
		return nil, err
	}
	tools := agent.Tools{Changes: in.Changes, Index: load}
	if reader, ok := sink.(historyReader); ok && taskID != "" {
		var once sync.Once
		var cached *model.PreviousReview
		var cachedErr error
		tools.History = func(callCtx context.Context) (*model.PreviousReview, error) {
			queryCtx := ctx
			if callCtx != nil {
				queryCtx = callCtx
			}
			once.Do(func() {
				cached, cachedErr = reader.PreviousReview(queryCtx, taskID)
			})
			return cached, cachedErr
		}
	}
	session, err := agent.NewSession(r.Agent, tools, plan.Metrics)
	if err != nil {
		return nil, err
	}
	if canEscalate {
		session.EnableEscalationReserve()
	}
	return session, nil
}

func (r *Runner) fingerprintInput(chunk model.ReviewInput, session *agent.Session) ([]byte, error) {
	if session == nil {
		return json.Marshal(chunk)
	}
	// 同一任务固定 head SHA 和历史查询截止时间。工具还可以读取其他分块的过滤后 Diff。
	return json.Marshal(struct {
		Chunk     model.ReviewInput
		Diff      *model.ChangeSet
		Agent     agent.Options
		Planner   Options
		Estimator string
	}{chunk, session.Tools.Changes, session.Options, r.Planner.Options, r.Planner.EstimatorName})
}

func promptFor(target TierTarget, session *agent.Session) string {
	if session != nil {
		return reviewer.AgentPromptVersion
	}
	return target.RequestMetadata.PromptVersion
}

func reviewChunk(ctx context.Context, target TierTarget, chunk model.ReviewInput, session *agent.Session, base, reservedOutput int, escalated bool) (model.ReviewResult, error) {
	if session == nil {
		return target.Reviewer.Review(ctx, chunk)
	}
	engine, ok := target.Reviewer.(agentReviewer)
	if !ok {
		return model.ReviewResult{}, fmt.Errorf("configured reviewer does not support agent tools")
	}
	return engine.ReviewAgent(ctx, chunk, session, base, reservedOutput, escalated)
}
