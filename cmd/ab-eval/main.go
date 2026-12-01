// ab-eval 使用与生产完全一致的 tokenreview.Runner，对同一批 PR Diff 执行对照组（无过滤全旗舰）与实验组（过滤+分级路由）A/B 评测。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"sort"
	"sync"
	"time"

	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

type evalLedger struct {
	mu    sync.Mutex
	calls []model.CallRecord
}

func (l *evalLedger) BeginCall(_ context.Context, rec model.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, rec)
	return nil
}

func (l *evalLedger) FinishCall(_ context.Context, rec model.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.calls {
		c := l.calls[i]
		if c.TaskID == rec.TaskID && c.Attempt == rec.Attempt && c.Chunk == rec.Chunk && c.Tier == rec.Tier {
			l.calls[i] = rec
			return nil
		}
	}
	l.calls = append(l.calls, rec)
	return nil
}

type groupSummary struct {
	Name              string
	Cases             int
	Succeeded         int
	Failed            int
	TotalEstPrompt    int
	TotalPromptTokens int
	TotalCompTokens   int
	TotalTokens       int
	TotalIssues       int
	BugCasesDetected  int
	BugCasesTotal     int
	CheapCalls        int
	FlagshipCalls     int
	Escalations       int
	KnownCostCalls    int
	TotalCalls        int
	CostRat           *big.Rat
	Latencies         []time.Duration
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	datasetPath := flag.String("dataset", "", "可选自定义评测集 JSON；留空使用内置 8 个代表性 PR 样本")
	dryRun := flag.Bool("dry-run", true, "离线演练模式（不调真实 LLM，仅验证过滤/分块/路由规则）；真实评测请传 -dry-run=false")
	contextWin := flag.Int("context", 32768, "上下文预算")
	maxOutput := flag.Int("max-output", 2048, "最大输出 Token")
	escalateHigh := flag.Bool("escalate-high", false, "普通模型检出 high 问题时是否自动升级旗舰复审")
	flag.Parse()

	cases := builtinDataset()
	if *datasetPath != "" {
		raw, err := os.ReadFile(*datasetPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &cases); err != nil {
			return err
		}
	}

	var (
		cheapTarget    tokenreview.TierTarget
		flagshipTarget tokenreview.TierTarget
		cheapHost      = "demo"
		flagshipHost   = "demo"
		plannerMaxOut  = *maxOutput
		policy         = tokenreview.DefaultRoutingPolicy()
	)
	policy.Enabled = true
	policy.EscalateOnInvalid = true
	policy.EscalateOnHigh = *escalateHigh

	if *dryRun {
		cheapTarget = tokenreview.TierTarget{
			Reviewer:        reviewer.NewDemo(),
			OutputLimit:     *maxOutput,
			RequestMetadata: model.ReviewMetadata{Provider: "demo", Model: "demo-cheap-v1", PromptVersion: "not-applicable"},
		}
		flagshipTarget = tokenreview.TierTarget{
			Reviewer:        reviewer.NewDemo(),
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
		policy = rcfg.Policy
		policy.EscalateOnHigh = *escalateHigh
		cheapHost = safeHost(rcfg.Cheap.BaseURL)
		flagshipHost = safeHost(rcfg.Flagship.BaseURL)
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

	baselineRunner := &tokenreview.Runner{
		Planner: tokenreview.Planner{
			Options:       tokenreview.Options{ContextWindow: *contextWin, MaxOutput: plannerMaxOut, SafetyMargin: 512, MaxChunks: 16, MaxTotalPrompt: 200000, Filter: false, Estimator: "char-class-v2"},
			Estimate:      reviewer.EstimateTokens,
			EstimatorName: "char-class-v2",
		},
		Next:            flagshipTarget.Reviewer,
		Pricing:         flagshipTarget.Pricing,
		FinalizeTimeout: 5 * time.Second,
		RequestMetadata: flagshipTarget.RequestMetadata,
		MaxConcurrency:  3,
	}

	optimizedRunner := &tokenreview.Runner{
		Planner: tokenreview.Planner{
			Options:       tokenreview.Options{ContextWindow: *contextWin, MaxOutput: plannerMaxOut, SafetyMargin: 512, MaxChunks: 16, MaxTotalPrompt: 200000, Filter: true, Estimator: "char-class-v2"},
			Estimate:      reviewer.EstimateTokens,
			EstimatorName: "char-class-v2",
		},
		FinalizeTimeout: 5 * time.Second,
		MaxConcurrency:  3,
		Routing: &tokenreview.RoutingRunnerOptions{
			Policy:   policy,
			Cheap:    cheapTarget,
			Flagship: flagshipTarget,
		},
	}

	fmt.Printf("Running A/B Eval (dry_run=%v, cases=%d, cheap=%s@%s, flagship=%s@%s, max_output=%d, escalate_high=%v)\n\n",
		*dryRun, len(cases), cheapTarget.RequestMetadata.Model, cheapHost, flagshipTarget.RequestMetadata.Model, flagshipHost, plannerMaxOut, policy.EscalateOnHigh)

	baseSum := evalGroup("Baseline (No Filter + Flagship Only)", baselineRunner, cases)
	optSum := evalGroup("Optimized (Tier0 Filter + risk-route-v1)", optimizedRunner, cases)

	printComparisonMarkdown(baseSum, optSum, *dryRun)
	return nil
}

func evalGroup(name string, runner *tokenreview.Runner, cases []evalCase) groupSummary {
	sum := groupSummary{Name: name, Cases: len(cases), CostRat: new(big.Rat)}
	fmt.Printf("### %s\n", name)
	fmt.Printf("| Case ID | Tier (Init->Final) | Est Prompt | Real Tokens | Cost (USD) | Issues | Latency |\n")
	fmt.Printf("| :--- | :--- | ---: | ---: | ---: | ---: | ---: |\n")

	for _, tc := range cases {
		if tc.HasKnownBug {
			sum.BugCasesTotal++
		}
		ledger := &evalLedger{}
		changesCopy := tc.Changes
		input := model.ReviewInput{Language: "diff", Changes: &changesCopy}
		started := time.Now()
		res, err := runner.ReviewTask(context.Background(), input, tc.ID, 1, ledger)
		dur := time.Since(started)
		sum.Latencies = append(sum.Latencies, dur)

		tierDesc := "flagship"
		estPrompt := 0
		if res.Metadata.Optimization != nil {
			estPrompt = res.Metadata.Optimization.PlannedEstimated
			sum.TotalEstPrompt += estPrompt
			if rt := res.Metadata.Optimization.Routing; rt != nil {
				tierDesc = rt.InitialTier + "->" + rt.FinalTier
			}
		}

		caseTokens := 0
		caseCost := new(big.Rat)
		hasCost := false
		for _, rec := range ledger.calls {
			sum.TotalCalls++
			if rec.Tier == model.ModelTierCheap {
				sum.CheapCalls++
			} else {
				sum.FlagshipCalls++
			}
			if rec.Escalated {
				sum.Escalations++
			}
			if rec.Metadata.Usage != nil {
				sum.TotalPromptTokens += rec.Metadata.Usage.PromptTokens
				sum.TotalCompTokens += rec.Metadata.Usage.CompletionTokens
				sum.TotalTokens += rec.Metadata.Usage.TotalTokens
				caseTokens += rec.Metadata.Usage.TotalTokens
			}
			if cStr := resolveCallCost(rec); cStr != nil {
				if r, ok := new(big.Rat).SetString(*cStr); ok {
					sum.KnownCostCalls++
					sum.CostRat.Add(sum.CostRat, r)
					caseCost.Add(caseCost, r)
					hasCost = true
				}
			}
		}

		if err != nil {
			sum.Failed++
			fmt.Fprintf(os.Stderr, "[%s] case=%s failed: %v\n", name, tc.ID, err)
			fmt.Printf("| `%s` | ERROR | %d | %d | - | - | %s |\n", tc.ID, estPrompt, caseTokens, dur.Round(time.Millisecond))
			continue
		}
		sum.Succeeded++
		sum.TotalIssues += len(res.Issues)
		if tc.HasKnownBug && len(res.Issues) > 0 {
			sum.BugCasesDetected++
		}
		costLabel := "N/A"
		if hasCost {
			costLabel = "$" + caseCost.FloatString(6)
		}
		fmt.Printf("| `%s` | `%s` | %d | %d | %s | %d | %s |\n",
			tc.ID, tierDesc, estPrompt, caseTokens, costLabel, len(res.Issues), dur.Round(time.Millisecond))
	}
	fmt.Println()
	return sum
}

// resolveCallCost 兼容部分供应商在响应中返回带日期后缀的模型名。
func resolveCallCost(rec model.CallRecord) *string {
	if rec.CostUSD != nil {
		return rec.CostUSD
	}
	if rec.Metadata.Usage == nil || rec.Pricing.InputPerMillion == "" {
		return nil
	}
	meta := rec.Metadata
	meta.Provider = "openai-compatible"
	meta.Model = rec.Pricing.Model
	return tokenreview.Cost(rec.Pricing, meta)
}

func printComparisonMarkdown(base, opt groupSummary, dryRun bool) {
	estCut := pctReduction(base.TotalEstPrompt, opt.TotalEstPrompt)
	tokCut := pctReduction(base.TotalTokens, opt.TotalTokens)
	costCut := "N/A"
	if base.CostRat.Sign() > 0 && opt.KnownCostCalls == opt.TotalCalls && base.KnownCostCalls == base.TotalCalls {
		diff := new(big.Rat).Sub(base.CostRat, opt.CostRat)
		ratio, _ := new(big.Rat).Quo(diff, base.CostRat).Float64()
		costCut = fmt.Sprintf("%.1f%%", ratio*100)
	}
	p50Base, p95Base := latencyPercentiles(base.Latencies)
	p50Opt, p95Opt := latencyPercentiles(opt.Latencies)

	fmt.Println("## A/B 汇总对比")
	if dryRun {
		fmt.Println("> 当前为 `-dry-run` 离线模式，仅验证规划估算输入与路由分流；请传入 `-dry-run=false` 获取真实 Token 与费用数据。")
	}
	fmt.Println()
	fmt.Println("| 指标 | 对照组（全旗舰无过滤） | 实验组（过滤 + 分级路由） | 变化 / 说明 |")
	fmt.Println("| :--- | ---: | ---: | :--- |")
	fmt.Printf("| 样本成功数 | %d / %d | %d / %d | - |\n", base.Succeeded, base.Cases, opt.Succeeded, opt.Cases)
	fmt.Printf("| 规划估算 Prompt（`char-class-v2`） | %d | %d | 削减 **%s** |\n", base.TotalEstPrompt, opt.TotalEstPrompt, estCut)
	fmt.Printf("| 真实消耗总 Token | %d | %d | 削减 **%s** |\n", base.TotalTokens, opt.TotalTokens, tokCut)
	fmt.Printf("| 真实估算总费用 (USD) | $%s | $%s | 降本 **%s** |\n", base.CostRat.FloatString(6), opt.CostRat.FloatString(6), costCut)
	fmt.Printf("| 模型分层调用分布 (cheap / flagship) | %d / %d | %d / %d | 级联升级 %d 次 |\n", base.CheapCalls, base.FlagshipCalls, opt.CheapCalls, opt.FlagshipCalls, opt.Escalations)
	fmt.Printf("| 埋点缺陷检出覆盖率 | %d / %d | %d / %d | 总检出 Issue: %d vs %d |\n", base.BugCasesDetected, base.BugCasesTotal, opt.BugCasesDetected, opt.BugCasesTotal, base.TotalIssues, opt.TotalIssues)
	fmt.Printf("| 单任务耗时 P50 / P95 | %s / %s | %s / %s | - |\n", p50Base, p95Base, p50Opt, p95Opt)
}

func pctReduction(before, after int) string {
	if before <= 0 {
		return "N/A"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(before-after)/float64(before))
}

func latencyPercentiles(in []time.Duration) (string, string) {
	if len(in) == 0 {
		return "-", "-"
	}
	cp := append([]time.Duration(nil), in...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	p50 := cp[(len(cp)-1)*50/100].Round(time.Millisecond).String()
	p95 := cp[(len(cp)-1)*95/100].Round(time.Millisecond).String()
	return p50, p95
}

func safeHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "unknown"
	}
	return u.Host
}
