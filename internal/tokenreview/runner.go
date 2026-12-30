package tokenreview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"golang.org/x/sync/errgroup"
)

// Reviewer 和普通审查器使用同一接口。Runner 是装饰器：先规划，再路由/分块调用，最后合并。
type Reviewer interface {
	Review(context.Context, model.ReviewInput) (model.ReviewResult, error)
}

// TierTarget 描述某一模型层级（cheap 或 flagship）对应的审查器、价格表与请求元信息。
type TierTarget struct {
	Reviewer        Reviewer
	Pricing         model.Pricing
	OutputLimit     int
	RequestMetadata model.ReviewMetadata
}

// RoutingRunnerOptions 为 Runner 注入双模型分级路由与自动升级能力。
type RoutingRunnerOptions struct {
	Policy   RoutingPolicy
	Cheap    TierTarget
	Flagship TierTarget
}

type Runner struct {
	Agent           agent.Options
	ContextSource   repocontext.Source
	ContextTokens   int
	ContextTimeout  time.Duration
	Planner         Planner
	Next            Reviewer
	Pricing         model.Pricing
	FinalizeTimeout time.Duration
	RequestMetadata model.ReviewMetadata // 在请求前记录配置的供应商/模型/Prompt 版本；响应后换成实际元信息。
	Routing         *RoutingRunnerOptions
	MaxConcurrency  int // 多 Chunk 并发上限；<=1 表示串行执行，>1 时使用 errgroup.SetLimit 有界并发。
}

// chunkOutcome 保存单个分块的全部执行输出，按分块下标写入预分配切片，避免多协程共享状态竞态。
type chunkOutcome struct {
	cached           bool
	part             model.ReviewResult
	metas            []model.ReviewMetadata
	costs            []*string
	escalated        bool
	escalationReason string
}

// Review 供无需数据库的离线 CLI 使用；生产 Worker 调用 ReviewTask，强制传入持久化账本。
func (r *Runner) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	return r.run(ctx, input, "", 0, nil)
}

func (r *Runner) ReviewTask(ctx context.Context, input model.ReviewInput, taskID string, attempt int, sink model.CallRecorder) (model.ReviewResult, error) {
	if sink == nil || taskID == "" {
		return model.ReviewResult{}, fmt.Errorf("%w: call recorder required", model.ErrPersistence)
	}
	return r.run(ctx, input, taskID, attempt, sink)
}

func (r *Runner) run(ctx context.Context, input model.ReviewInput, taskID string, attempt int, sink model.CallRecorder) (model.ReviewResult, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return model.ReviewResult{}, err
	}
	if r.FinalizeTimeout <= 0 {
		return model.ReviewResult{}, fmt.Errorf("reviewer and finalize timeout required")
	}
	routingEnabled := r.Routing != nil && r.Routing.Policy.Enabled
	if routingEnabled {
		if err := r.Routing.Policy.Validate(); err != nil {
			return model.ReviewResult{}, err
		}
		if r.Routing.Cheap.Reviewer == nil || r.Routing.Flagship.Reviewer == nil {
			return model.ReviewResult{}, fmt.Errorf("cheap and flagship reviewers are required when routing is enabled")
		}
		if err := ValidatePricing(r.Routing.Cheap.Pricing); err != nil {
			return model.ReviewResult{}, err
		}
		if err := ValidatePricing(r.Routing.Flagship.Pricing); err != nil {
			return model.ReviewResult{}, err
		}
	} else {
		if r.Next == nil {
			return model.ReviewResult{}, fmt.Errorf("reviewer and finalize timeout required")
		}
		if err := ValidatePricing(r.Pricing); err != nil {
			return model.ReviewResult{}, err
		}
	}

	plan, err := r.Planner.Plan(input)
	if err != nil {
		return model.ReviewResult{}, err
	}
	result := model.ReviewResult{Issues: []model.Issue{}, Metadata: model.ReviewMetadata{Provider: "none", Model: "not-called", PromptVersion: "not-applicable", Optimization: &plan.Metrics}}
	if len(plan.Inputs) == 0 {
		if routingEnabled {
			plan.Metrics.Routing = &model.RoutingDecision{
				Enabled:       true,
				PolicyVersion: RoutingPolicyVersion,
				Reasons:       []string{"all_files_filtered"},
				CheapModel:    r.Routing.Cheap.RequestMetadata.Model,
				FlagshipModel: r.Routing.Flagship.RequestMetadata.Model,
			}
		}
		result.Summary = "本次范围全部被过滤或无新增文本，未调用模型；请查看 optimization.skipped。这不表示代码安全。"
		return result, nil
	}

	var decision *model.RoutingDecision
	if routingEnabled {
		d := Classify(r.Routing.Policy, plan.FilteredInput, r.Routing.Cheap.RequestMetadata.Model, r.Routing.Flagship.RequestMetadata.Model)
		decision = &d
		plan.Metrics.Routing = decision
	}

	var g *errgroup.Group
	runCtx := ctx
	if r.MaxConcurrency > 1 && len(plan.Inputs) > 1 {
		g, runCtx = errgroup.WithContext(ctx)
		g.SetLimit(r.MaxConcurrency)
		defer func() {
			if g != nil {
				_ = g.Wait()
			}
		}()
	}

	var usage model.TokenUsage
	load := r.contextLoader(runCtx, plan.FilteredInput)
	if err := r.addContext(runCtx, &plan, load); err != nil {
		return model.ReviewResult{}, err
	}
	canEscalate := routingEnabled && decision != nil && decision.InitialTier == model.ModelTierCheap &&
		(r.Routing.Policy.EscalateOnInvalid || r.Routing.Policy.EscalateOnHigh)
	session, err := r.newAgent(runCtx, &plan, load, taskID, sink, canEscalate)
	if err != nil {
		return model.ReviewResult{}, err
	}
	knownUsage := true
	var callCosts []*string
	firstMeta := true
	recordMeta := func(meta model.ReviewMetadata) {
		if firstMeta {
			firstMeta = false
			result.Metadata.Provider = meta.Provider
			result.Metadata.Model = meta.Model
			result.Metadata.PromptVersion = meta.PromptVersion
		} else {
			if result.Metadata.Model != meta.Model {
				result.Metadata.Model = "mixed"
			}
			if result.Metadata.Provider != meta.Provider {
				result.Metadata.Provider = "mixed"
			}
			if result.Metadata.PromptVersion != meta.PromptVersion {
				result.Metadata.PromptVersion = "mixed"
			}
		}
		if u := meta.Usage; u != nil {
			usage.PromptTokens += u.PromptTokens
			usage.CompletionTokens += u.CompletionTokens
			usage.TotalTokens += u.TotalTokens
		} else {
			knownUsage = false
		}
	}

	execOne := func(callCtx context.Context, chunkIdx int, chunk model.ReviewInput, chunkSHA string, tier string, target TierTarget, escalatedFrom, escalationReason string) (model.ReviewResult, model.ReviewMetadata, *string, bool, string, error) {
		outLimit := target.OutputLimit
		if outLimit <= 0 {
			outLimit = r.Planner.Options.MaxOutput
		}
		// 初始分块沿用 NewSession 按 plan.Metrics.OutputLimit 的预留；升级分块按目标层级实际输出上限重新预留。
		reservedOut := plan.Metrics.OutputLimit
		if escalatedFrom != "" {
			reservedOut = outLimit
		}
		if err := callCtx.Err(); err != nil {
			if session != nil && escalatedFrom == "" {
				session.Release(plan.Estimates[chunkIdx], reservedOut)
			}
			return model.ReviewResult{}, model.ReviewMetadata{}, nil, false, "", err
		}
		target.RequestMetadata.PromptVersion = promptFor(target, session)
		if session != nil && escalatedFrom != "" && !session.Reserve(plan.Estimates[chunkIdx], reservedOut) {
			return model.ReviewResult{}, model.ReviewMetadata{}, nil, false, "", fmt.Errorf("%w: %w", model.ErrRuntimeTokenBudget, model.ErrTokenBudget)
		}
		handedOff := false
		defer func() {
			if session != nil && !handedOff {
				session.Release(plan.Estimates[chunkIdx], reservedOut)
			}
		}()
		record := model.CallRecord{
			TaskID:           taskID,
			Attempt:          attempt,
			Chunk:            chunkIdx + 1,
			Tier:             tier,
			EscalatedFrom:    escalatedFrom,
			EscalationReason: escalationReason,
			Status:           "started",
			EstimatedPrompt:  plan.Estimates[chunkIdx],
			InputSHA256:      chunkSHA,
			PolicyVersion:    PolicyVersion,
			Estimator:        r.Planner.EstimatorName,
			OutputLimit:      outLimit,
			Pricing:          target.Pricing,
		}
		if sink != nil {
			record.Metadata = target.RequestMetadata
			if err := sink.BeginCall(callCtx, record); err != nil {
				return model.ReviewResult{}, model.ReviewMetadata{}, nil, false, "", err
			}
		}
		callStart := time.Now()
		var part model.ReviewResult
		var callErr error
		if session != nil {
			if _, ok := target.Reviewer.(agentReviewer); ok {
				handedOff = true
			}
		}
		part, callErr = reviewChunk(callCtx, target, chunk, session, record.EstimatedPrompt, reservedOut, escalatedFrom != "")
		if trace := part.Metadata.Agent; trace != nil {
			record.EstimatedPrompt = 0
			for _, round := range trace.Rounds {
				record.EstimatedPrompt += round.EstimatedPrompt
			}
		}
		if part.Metadata.Provider == "" {
			part.Metadata.Provider = target.RequestMetadata.Provider
		}
		if part.Metadata.Model == "" {
			part.Metadata.Model = target.RequestMetadata.Model
		}
		if part.Metadata.PromptVersion == "" {
			part.Metadata.PromptVersion = target.RequestMetadata.PromptVersion
		}
		record.Metadata = part.Metadata
		record.Metadata.LatencyMS = time.Since(callStart).Milliseconds()
		record.CostUSD = Cost(target.Pricing, record.Metadata)
		record.Status = "succeeded"
		if callErr != nil {
			record.Status = "failed"
		}

		shouldEscalate := false
		nextEscReason := ""
		if routingEnabled && tier == model.ModelTierCheap {
			if callErr != nil && errors.Is(callErr, model.ErrInvalidResult) && r.Routing.Policy.EscalateOnInvalid {
				shouldEscalate = true
				nextEscReason = "invalid_model_output"
			} else if callErr == nil && r.Routing.Policy.EscalateOnHigh && hasHighSeverity(part.Issues) {
				shouldEscalate = true
				nextEscReason = "high_severity_issue"
			}
		}
		if shouldEscalate {
			record.Escalated = true
			record.EscalationReason = nextEscReason
		}
		if callErr == nil && !shouldEscalate {
			cached := part
			cached.Metadata.Optimization = nil
			cached.Metadata.Agent = nil // 轨迹保存在同笔 record.Metadata 中。
			record.CachedResult = &cached
		}

		if sink != nil {
			// 父任务超时后仍给账本一个很短的独立收尾预算；绝不能用它启动下一次模型请求。
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(callCtx), r.FinalizeTimeout)
			err := sink.FinishCall(finishCtx, record)
			cancel()
			if err != nil {
				return model.ReviewResult{}, model.ReviewMetadata{}, nil, false, "", err
			}
		}
		return part, record.Metadata, record.CostUSD, shouldEscalate, nextEscReason, callErr
	}

	cacheReader, hasCache := sink.(model.CallCacheReader)
	runChunk := func(callCtx context.Context, i int, chunk model.ReviewInput) (chunkOutcome, error) {
		if err := callCtx.Err(); err != nil {
			return chunkOutcome{}, err
		}
		data, err := r.fingerprintInput(chunk, session)
		if err != nil {
			return chunkOutcome{}, err
		}
		sum := sha256.Sum256(data)
		chunkSHA := hex.EncodeToString(sum[:])

		var tier string
		var target TierTarget
		if routingEnabled {
			tier = decision.InitialTier
			if tier == model.ModelTierFlagship {
				target = r.Routing.Flagship
			} else {
				target = r.Routing.Cheap
			}
		} else {
			target = TierTarget{
				Reviewer:        r.Next,
				Pricing:         r.Pricing,
				OutputLimit:     r.Planner.Options.MaxOutput,
				RequestMetadata: r.RequestMetadata,
			}
		}

		// 任务重试（attempt > 1）时优先复用同一任务历史已成功的同指纹分块结果，避免前序成功分块重复烧钱。
		if attempt > 1 && hasCache && taskID != "" {
			if cached, found, cacheErr := cacheReader.FindSucceededCall(callCtx, taskID, chunkSHA, tier, PolicyVersion, promptFor(target, session)); cacheErr == nil && found && cached.CachedResult != nil {
				if session != nil {
					session.Release(plan.Estimates[i], plan.Metrics.OutputLimit)
				}
				return chunkOutcome{
					cached: true,
					part:   *cached.CachedResult,
					metas:  []model.ReviewMetadata{cached.Metadata},
					costs:  []*string{cached.CostUSD},
				}, nil
			}
			if routingEnabled && tier == model.ModelTierCheap {
				if cached, found, cacheErr := cacheReader.FindSucceededCall(callCtx, taskID, chunkSHA, model.ModelTierFlagship, PolicyVersion, promptFor(r.Routing.Flagship, session)); cacheErr == nil && found && cached.CachedResult != nil {
					if session != nil {
						session.Release(plan.Estimates[i], plan.Metrics.OutputLimit)
					}
					return chunkOutcome{
						cached:           true,
						part:             *cached.CachedResult,
						metas:            []model.ReviewMetadata{cached.Metadata},
						costs:            []*string{cached.CostUSD},
						escalated:        true,
						escalationReason: cached.EscalationReason,
					}, nil
				}
			}
		}

		var out chunkOutcome
		part, meta, cost, shouldEscalate, escReason, callErr := execOne(callCtx, i, chunk, chunkSHA, tier, target, "", "")
		out.metas = append(out.metas, meta)
		out.costs = append(out.costs, cost)
		if shouldEscalate {
			if err := callCtx.Err(); err != nil {
				return chunkOutcome{}, err
			}
			out.escalated = true
			out.escalationReason = escReason
			part, meta, cost, _, _, callErr = execOne(callCtx, i, chunk, chunkSHA, model.ModelTierFlagship, r.Routing.Flagship, model.ModelTierCheap, escReason)
			out.metas = append(out.metas, meta)
			out.costs = append(out.costs, cost)
		}
		if callErr != nil {
			return chunkOutcome{}, callErr
		} // 全部成功才生成最终报告；已有调用事实留在账本。
		out.part = part
		return out, nil
	}

	outcomes := make([]chunkOutcome, len(plan.Inputs))
	if g != nil {
		for i, chunk := range plan.Inputs {
			idx, ch := i, chunk
			g.Go(func() error {
				out, err := runChunk(runCtx, idx, ch)
				if err != nil {
					return err
				}
				outcomes[idx] = out // 每个协程只写自己专属的下标槽位，无数据竞争。
				return nil
			})
		}
		waitErr := g.Wait()
		g = nil
		if waitErr != nil {
			return model.ReviewResult{}, waitErr
		}
	} else {
		for i, chunk := range plan.Inputs {
			out, err := runChunk(ctx, i, chunk)
			if err != nil {
				return model.ReviewResult{}, err
			}
			outcomes[i] = out
		}
	}

	if session != nil {
		metrics := session.Metrics()
		for _, out := range outcomes {
			if out.cached {
				metrics.CachedChunks++
			}
		}
		plan.Metrics.Agent = &metrics
	}
	seen := map[model.Issue]bool{} // 只去除完全相同的问题，不能把同一行的不同问题误合并。
	for _, out := range outcomes {
		for _, meta := range out.metas {
			recordMeta(meta)
		}
		callCosts = append(callCosts, out.costs...)
		if out.escalated && decision != nil {
			decision.FinalTier = model.ModelTierFlagship
			decision.Escalated = true
			if decision.EscalationReason == "" {
				decision.EscalationReason = out.escalationReason
			}
		}
		for _, issue := range out.part.Issues {
			if !seen[issue] {
				seen[issue] = true
				result.Issues = append(result.Issues, issue)
			}
		}
		// 单块保留供应商总结；多块用确定性总结，避免为了合并再付一次 LLM 费用。
		if len(plan.Inputs) == 1 {
			result.Summary = out.part.Summary
		}
	}
	if len(plan.Inputs) > 1 {
		result.Summary = fmt.Sprintf("已完成 %d 个分块，合并得到 %d 条待人工确认的问题。分块可能缺少跨块语义；仅覆盖提交的 Diff，过滤范围见 optimization.skipped。", len(plan.Inputs), len(result.Issues))
	}
	if result.Metadata.Provider == "demo" {
		result.Summary = "离线演示，未调用 AI、未进行真实代码分析。" + result.Summary
	}
	if knownUsage {
		result.Metadata.Usage = &usage
	}
	result.Metadata.LatencyMS = time.Since(started).Milliseconds()
	result.Metadata.Optimization.CostUSD = SumCosts(callCosts)
	return result, nil
}

func hasHighSeverity(issues []model.Issue) bool {
	for _, issue := range issues {
		if issue.Severity == "high" {
			return true
		}
	}
	return false
}
