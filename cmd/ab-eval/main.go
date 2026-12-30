// ab-eval 通过生产 Runner 对比全量、过滤、路由、仓库检索四种策略。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	datasetPath := flag.String("dataset", "", "可选自定义评测集 JSON；留空使用内置 32 个 PR 样本")
	dryRun := flag.Bool("dry-run", true, "离线演练模式（不调真实 LLM，仅验证过滤/分块/路由规则）；真实评测请传 -dry-run=false")
	contextWin := flag.Int("context", 32768, "上下文预算")
	maxOutput := flag.Int("max-output", 2048, "最大输出 Token")
	escalateHigh := flag.Bool("escalate-high", false, "普通模型检出 high 问题时是否自动升级旗舰复审")
	groups := flag.String("groups", "A,B,C,D", "逗号分隔的实验组（可选 A,B,C,D,E,F）")
	ids := flag.String("cases", "", "逗号分隔的样例 ID（默认全部）")
	extra := flag.Int("context-tokens", 1500, "D/F 组每个任务附加的最大估算输入 Token")
	agentRounds := flag.Int("agent-rounds", 4, "E/F 组每分块最大 Agent 轮数（2..8）")
	agentTools := flag.Int("agent-tools", 6, "E/F 组每次任务最大工具调用次数（1..32）")
	agentTokens := flag.Int("agent-tokens", 100000, "E/F 组每次任务估算输入与输出预留上限")
	out := flag.String("out", "", "增量保存 JSON 明细")
	replay := flag.String("replay", "", "读取真实评测 JSON，按数据集重新判分，不调用模型")
	export := flag.String("export-dataset", "", "只导出带标签的数据集 JSON，不发起模型请求")
	capUSD := flag.String("max-usd", "", "可选美元估算预算，启用时禁止 HTTP 重试，缺少单价则停止")
	interval := flag.Duration("interval", 0, "真实评测中每两个样例开始时间的最小间隔，例如 22s")
	flag.Parse()
	if *extra < 1 || *extra > 32000 {
		return fmt.Errorf("context-tokens must be 1..32000")
	}

	cases := builtinDataset()
	if *datasetPath != "" {
		raw, err := os.ReadFile(*datasetPath)
		if err != nil {
			return err
		}
		cases = nil
		if err := json.Unmarshal(raw, &cases); err != nil {
			return err
		}
	}

	if err := validate(cases); err != nil {
		return err
	}
	if *ids != "" {
		byID := map[string]evalCase{}
		for _, c := range cases {
			byID[c.ID] = c
		}
		cases = nil
		for _, id := range strings.Split(*ids, ",") {
			c, ok := byID[id]
			if !ok {
				return fmt.Errorf("unknown or duplicate case %q", id)
			}
			cases = append(cases, c)
			delete(byID, id)
		}
	}
	if *export != "" {
		return saveJSON(*export, cases)
	}
	if *replay != "" {
		report, err := rescore(*replay, cases)
		if err != nil {
			return err
		}
		report.print()
		if *out != "" {
			return saveJSON(*out, report)
		}
		return nil
	}
	agentOpts := agent.Options{Enabled: true, MaxRounds: *agentRounds, MaxTools: *agentTools, MaxTokens: *agentTokens}
	if err := agentOpts.Validate(); err != nil {
		return err
	}
	order := strings.Split(*groups, ",")
	seen := map[string]bool{}
	for _, id := range order {
		if len(id) != 1 || !strings.Contains("ABCDEF", id) || seen[id] {
			return fmt.Errorf("invalid or duplicate group %q", id)
		}
		seen[id] = true
	}
	var budget *spendingLimit
	if *capUSD != "" && !*dryRun {
		cap, ok := new(big.Rat).SetString(*capUSD)
		if !ok || cap.Sign() <= 0 {
			return fmt.Errorf("max-usd must be positive")
		}
		budget = &spendingLimit{remaining: cap}
	}
	var (
		cheapTarget    tokenreview.TierTarget
		flagshipTarget tokenreview.TierTarget

		plannerMaxOut = *maxOutput
		policy        = tokenreview.DefaultRoutingPolicy()
	)
	policy.Enabled = true
	policy.EscalateOnInvalid = true
	policy.EscalateOnHigh = *escalateHigh

	if *dryRun {
		cheapTarget = tokenreview.TierTarget{
			Reviewer:        demoAgentReviewer{next: reviewer.NewDemo()},
			OutputLimit:     *maxOutput,
			RequestMetadata: model.ReviewMetadata{Provider: "demo", Model: "demo-cheap-v1", PromptVersion: "not-applicable"},
		}
		flagshipTarget = tokenreview.TierTarget{
			Reviewer:        demoAgentReviewer{next: reviewer.NewDemo()},
			OutputLimit:     *maxOutput,
			RequestMetadata: model.ReviewMetadata{Provider: "demo", Model: "demo-flagship-v1", PromptVersion: "not-applicable"},
		}
	} else {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		if cfg.ReviewMode != "openai-compatible" {
			return fmt.Errorf("真实评测请设置 REVIEW_MODE=openai-compatible 及 LLM_ROUTING_ENABLED=true")
		}
		_, fallbackPricing, err := config.LoadTokens(*maxOutput, cfg.LLMModel)
		if err != nil {
			return err
		}
		rcfg, err := config.LoadRouting(cfg, fallbackPricing)
		if err != nil {
			return err
		}
		if !rcfg.Enabled {
			return fmt.Errorf("请设置 LLM_ROUTING_ENABLED=true 并配置 LLM_CHEAP_* 与 LLM_FLAGSHIP_*")
		}
		if budget != nil {
			rcfg.Cheap.MaxRetries = 0
			rcfg.Flagship.MaxRetries = 0
		}
		policy = rcfg.Policy
		policy.EscalateOnHigh = *escalateHigh

		if rcfg.Cheap.MaxOutputTokens > plannerMaxOut {
			plannerMaxOut = rcfg.Cheap.MaxOutputTokens
		}
		if rcfg.Flagship.MaxOutputTokens > plannerMaxOut {
			plannerMaxOut = rcfg.Flagship.MaxOutputTokens
		}
		cheapEng, err := app.NewEndpointReviewer(cfg.ReviewMode, rcfg.Cheap, 0)
		if err != nil {
			return err
		}
		flagshipEng, err := app.NewEndpointReviewer(cfg.ReviewMode, rcfg.Flagship, 0)
		if err != nil {
			return err
		}
		cheapTarget = tokenreview.TierTarget{
			Reviewer:        cheapEng,
			Pricing:         rcfg.Cheap.Pricing,
			OutputLimit:     rcfg.Cheap.MaxOutputTokens,
			RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: rcfg.Cheap.Model, PromptVersion: reviewer.PromptVersion},
		}
		flagshipTarget = tokenreview.TierTarget{
			Reviewer:        flagshipEng,
			Pricing:         rcfg.Flagship.Pricing,
			OutputLimit:     rcfg.Flagship.MaxOutputTokens,
			RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: rcfg.Flagship.Model, PromptVersion: reviewer.PromptVersion},
		}
	}

	opts := tokenreview.Options{ContextWindow: *contextWin, MaxOutput: plannerMaxOut, SafetyMargin: 512, MaxChunks: 16, MaxTotalPrompt: 200000, Estimator: "char-class-v2"}
	if err := opts.Validate(); err != nil {
		return err
	}
	report := experiment{DryRun: *dryRun, Cheap: cheapTarget.RequestMetadata.Model, Flagship: flagshipTarget.RequestMetadata.Model, Prompt: reviewer.PromptVersion, ContextTokens: *extra, MaxOutput: plannerMaxOut, EscalateHigh: policy.EscalateOnHigh, MaxUSD: *capUSD}
	failed := false
	var next time.Time
	for _, id := range order {
		opts.Filter = id != "A"
		runner := tokenreview.Runner{
			Planner: tokenreview.Planner{Options: opts, Estimate: reviewer.EstimateTokens, EstimatorName: opts.Estimator},
			Next:    flagshipTarget.Reviewer, Pricing: flagshipTarget.Pricing, RequestMetadata: flagshipTarget.RequestMetadata, FinalizeTimeout: 5 * time.Second,
			MaxConcurrency: 3,
		}
		if id == "C" || id == "D" || id == "E" || id == "F" {
			runner.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: cheapTarget, Flagship: flagshipTarget}
		}
		if id == "E" || id == "F" {
			runner.Agent = agentOpts
		}
		report.Groups = append(report.Groups, group{ID: id})
		g := &report.Groups[len(report.Groups)-1]
		for _, tc := range cases {
			if id == "D" || id == "F" {
				runner.ContextTokens = *extra
				runner.ContextSource = fixtureSource(tc.Files)
			} else if id == "E" {
				runner.ContextTokens = 0
				runner.ContextSource = fixtureSource(tc.Files)
			}
			if !*dryRun && *interval > 0 {
				time.Sleep(time.Until(next))
				next = time.Now().Add(*interval)
			}
			row := runCase(&runner, tc, *dryRun, budget)
			if row.Error != "" {
				failed = true
			}
			g.Rows = append(g.Rows, row)
			g.aggregate(*dryRun)
			fmt.Fprintf(os.Stderr, "[%s] %s %s %s\n", id, tc.ID, row.Tier, row.Error)
			if *out != "" {
				if err := saveJSON(*out, report); err != nil {
					return err
				}
			}
			if budget != nil && budget.stopped {
				report.print()
				return fmt.Errorf("已停止，剩余估算预算不足或价格未知")
			}
		}
	}
	report.print()
	if failed {
		return fmt.Errorf("评测存在失败样例，请检查明细")
	}
	return nil
}

// 内存快照仅用于评测。Runner 不读取评测进程的工作目录。
type fixtureSource map[string]string

func (s fixtureSource) LoadGo(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
	return repocontext.Snapshot{Files: s}, nil
}

// demoAgentReviewer 仅用于 -dry-run 离线演练 E/F 组的调度与预算路径，不调用真实模型。
type demoAgentReviewer struct {
	next tokenreview.Reviewer
}

func (d demoAgentReviewer) Review(ctx context.Context, in model.ReviewInput) (model.ReviewResult, error) {
	return d.next.Review(ctx, in)
}

func (d demoAgentReviewer) ReviewAgent(ctx context.Context, in model.ReviewInput, s *agent.Session, base, reservedOut int, _ bool) (model.ReviewResult, error) {
	s.RecordRound(base, reservedOut)
	res, err := d.next.Review(ctx, in)
	res.Metadata.Agent = &model.AgentTrace{
		Stop:   "completed",
		Rounds: []model.AgentRound{{EstimatedPrompt: base}},
	}
	return res, err
}

func runCase(r *tokenreview.Runner, tc evalCase, dry bool, budget *spendingLimit) row {
	input := model.ReviewInput{Language: "diff", Changes: &tc.Changes}
	if r.Agent.Enabled {
		input.Source = &model.GitHubSource{
			Repo: "example/sample", Event: "pull_request", Action: "opened", PRNumber: 1,
			Ref: "feature/eval", DeliveryID: "sample",
			BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("2", 40),
		}
	} else if tc.Files != nil {
		input.Source = &model.GitHubSource{Repo: "example/sample", Event: "push", Ref: "refs/heads/main", DeliveryID: "sample", BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("2", 40)}
	}
	l := &evalLedger{budget: budget}
	if r.Agent.Enabled {
		l.agentRounds = r.Agent.MaxRounds
	}
	start := time.Now()
	res, err := r.ReviewTask(context.Background(), input, tc.ID, 1, l)
	v := row{ID: tc.ID, ElapsedUS: time.Since(start).Microseconds(), Tier: "flagship", Calls: l.calls, Labels: tc.Targets}
	if err != nil {
		v.Error = err.Error()
		v.Tier = "ERROR"
	} else {
		p := res.Metadata.Optimization
		v.Estimated = p.PlannedEstimated
		v.Retrieval = p.Retrieval
		v.Agent = p.Agent
		v.Issues = res.Issues
		if p.Routing != nil {
			v.Tier = p.Routing.InitialTier + "->" + p.Routing.FinalTier
		}
		if p.ChunkCount == 0 {
			v.Tier = "skipped"
		}
	}
	if !dry {
		c, hits := score(tc.Targets, v.Issues)
		v.Counts = &c
		v.Matches = hits
	}
	return v
}
