package tokenreview

import (
	"context"
	"errors"
	"sync"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
)

type indexLoader func(context.Context) (*repocontext.Index, bool, string)

// 每次任务只读取一次固定 SHA。未开启静态检索时，直到首次 Go 工具调用才发起请求。
func (r *Runner) contextLoader(ctx context.Context, in model.ReviewInput) indexLoader {
	var once sync.Once
	var index *repocontext.Index
	var partial bool
	var status string
	return func(callCtx context.Context) (*repocontext.Index, bool, string) {
		loadCtx := ctx
		if callCtx != nil {
			loadCtx = callCtx
		}
		once.Do(func() { index, partial, status = r.loadContext(loadCtx, in) })
		return index, partial, status
	}
}

func (r *Runner) loadContext(ctx context.Context, in model.ReviewInput) (*repocontext.Index, bool, string) {
	if in.Changes == nil {
		return nil, false, "no_snapshot"
	}
	var paths []string
	for _, f := range in.Changes.Files {
		if repocontext.Eligible(f.Path) {
			paths = append(paths, f.Path)
		}
	}
	if len(paths) == 0 {
		return nil, false, "no_go"
	}
	source := in.Source
	if source == nil || source.Validate() != nil {
		return nil, false, "no_snapshot"
	}
	if r.ContextSource == nil {
		return nil, false, "unavailable"
	}
	timeout := r.ContextTimeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	fetch, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	snap, err := r.ContextSource.LoadGo(fetch, *source, paths)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, false, "timeout"
		}
		return nil, false, "unavailable"
	}
	index, err := repocontext.Build(fetch, snap)
	if err != nil {
		return nil, false, "timeout"
	}

	return index, snap.Partial || index.FileCount() != len(snap.Files), "ready"
}

// addContext 在过滤、分块和路由之后执行，与 Agent 共享只读索引。
func (r *Runner) addContext(ctx context.Context, p *Plan, load indexLoader) error {
	if r.ContextSource == nil || r.ContextTokens <= 0 || p.FilteredInput.Changes == nil {
		return nil
	}
	m := &model.RetrievalMetrics{Selected: []model.ContextRef{}}
	p.Metrics.Retrieval = m
	index, partial, status := load(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if src := p.FilteredInput.Source; src != nil && src.Validate() == nil {
		m.HeadSHA = src.HeadSHA
	}
	if index == nil {
		m.Status = status
		return nil
	}
	m.IndexedFiles = index.FileCount()
	m.Partial = partial
	m.Status = "no_match"
	limit := r.Planner.Options
	window := limit.ContextWindow - limit.MaxOutput - limit.SafetyMargin
	// 轮流尝试各块最高优先级的候选，避免第一块的低相关片段占满总预算。
	candidates := make([][]model.CodeSnippet, len(p.Inputs))
	maxRank := 0
	for i, in := range p.Inputs {
		candidates[i] = index.Candidates(in.Changes)
		m.Candidates += len(candidates[i])
		maxRank = max(maxRank, len(candidates[i]))
	}
	if m.Candidates > 0 {
		m.Status = "budget"
	}
	for rank := 0; rank < maxRank; rank++ {
		for i, list := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			if rank >= len(list) || len(p.Inputs[i].Context) >= 8 {
				continue
			}
			item := list[rank]
			item.Chunk = i + 1
			proposed := p.Inputs[i]
			proposed.Context = append(proposed.Context, item)
			n, err := r.Planner.Estimate(proposed)
			if err != nil {
				return err
			}
			delta := n - p.Estimates[i]
			if delta < 0 || n > window || delta > limit.MaxTotalPrompt-p.Metrics.PlannedEstimated || delta > r.ContextTokens-m.EstimatedTokens {
				continue
			}
			// 同时开启 PR Agent 时，静态片段不得挤占基础分块在 AGENT_MAX_TOKENS 内的必留额度。
			if r.Agent.Enabled && p.FilteredInput.Source != nil && p.FilteredInput.Source.Event == "pull_request" {
				agentLeft := r.Agent.MaxTokens - p.Metrics.ChunkCount*p.Metrics.OutputLimit - p.Metrics.PlannedEstimated
				if delta > agentLeft {
					continue
				}
			}
			p.Inputs[i] = proposed
			p.Estimates[i] = n
			p.Metrics.PlannedEstimated += delta
			m.EstimatedTokens += delta
			m.Selected = append(m.Selected, item.ContextRef)
			m.Status = "included"
		}
	}
	return nil
}
