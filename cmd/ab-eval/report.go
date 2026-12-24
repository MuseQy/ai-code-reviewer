package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sort"
	"sync"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
)

type spendingLimit struct {
	remaining *big.Rat
	stopped   bool
}

type callKey struct {
	chunk int
	tier  string
}

type evalLedger struct {
	mu          sync.Mutex
	budget      *spendingLimit
	agentRounds int
	reserved    map[callKey]*big.Rat
	calls       []call
}

// 每个样例顺序运行，其内部多个分块可并发。每次调用先按启动基数扣除保守估算，
// 并记录原始预扣金额；仅在供应商返回完整用量时退回当初预扣额并扣减实际费用，
// 避免 Agent 结束时改写 EstimatedPrompt 导致预扣与退款基数不一致。未知用量保留预扣。
func (l *evalLedger) reserveFor(r model.CallRecord) *big.Rat {
	promptEst := 2*r.EstimatedPrompt + 128
	outputEst := r.OutputLimit
	if l.agentRounds > 1 {
		promptEst = l.agentRounds * (2*r.EstimatedPrompt + 1024)
		outputEst = l.agentRounds * r.OutputLimit
	}
	m := model.ReviewMetadata{Provider: "openai-compatible", Model: r.Pricing.Model, Usage: &model.TokenUsage{PromptTokens: promptEst, CompletionTokens: outputEst}}
	cost := tokenreview.Cost(r.Pricing, m)
	if cost == nil {
		return nil
	}
	v, _ := new(big.Rat).SetString(*cost)
	return v
}

func (l *evalLedger) BeginCall(_ context.Context, r model.CallRecord) error {
	if b := l.budget; b != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		v := l.reserveFor(r)
		if v == nil || b.stopped || b.remaining.Cmp(v) < 0 {
			b.stopped = true
			return fmt.Errorf("insufficient estimated budget or missing price")
		}
		b.remaining.Sub(b.remaining, v)
		if l.reserved == nil {
			l.reserved = map[callKey]*big.Rat{}
		}
		l.reserved[callKey{chunk: r.Chunk, tier: r.Tier}] = new(big.Rat).Set(v)
	}
	return nil
}

type call struct {
	Chunk     int               `json:"chunk"`
	Tier      string            `json:"tier"`
	Model     string            `json:"model"`
	Status    string            `json:"status"`
	Usage     *model.TokenUsage `json:"usage"`
	Price     model.Pricing     `json:"price"`
	Cost      *string           `json:"estimated_usd"`
	LatencyMS int64             `json:"latency_ms"`
	InputSHA  string            `json:"input_sha256"`
	Agent     *model.AgentTrace `json:"agent,omitempty"`
}

func (l *evalLedger) FinishCall(_ context.Context, r model.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	// 评测按请求端点的配置单价估算，另保留实际返回名称以便复核模型别名。
	meta := r.Metadata
	meta.Model = r.Pricing.Model
	cost := tokenreview.Cost(r.Pricing, meta)
	key := callKey{chunk: r.Chunk, tier: r.Tier}
	orig := l.reserved[key]
	delete(l.reserved, key)
	if b := l.budget; b != nil && cost != nil && orig != nil {
		actual, _ := new(big.Rat).SetString(*cost)
		b.remaining.Add(b.remaining, orig)
		b.remaining.Sub(b.remaining, actual)
	}
	tier := r.Tier
	if tier == "" {
		tier = "flagship"
	}
	l.calls = append(l.calls, call{r.Chunk, tier, r.Metadata.Model, r.Status, r.Metadata.Usage, r.Pricing, cost, r.Metadata.LatencyMS, r.InputSHA256, r.Metadata.Agent})
	return nil
}

type experiment struct {
	DryRun        bool    `json:"dry_run"`
	Cheap         string  `json:"cheap"`
	Flagship      string  `json:"flagship"`
	Prompt        string  `json:"prompt_version"`
	ContextTokens int     `json:"context_tokens"`
	MaxOutput     int     `json:"max_output"`
	EscalateHigh  bool    `json:"escalate_high"`
	MaxUSD        string  `json:"max_estimated_usd,omitempty"`
	Groups        []group `json:"groups"`
}

type row struct {
	ID          string                  `json:"id"`
	Tier        string                  `json:"tier"`
	Estimated   int                     `json:"estimated_prompt"`
	ElapsedUS   int64                   `json:"elapsed_us"`
	Error       string                  `json:"error,omitempty"`
	Retrieval   *model.RetrievalMetrics `json:"retrieval,omitempty"`
	Agent       *model.AgentMetrics     `json:"agent,omitempty"`
	Calls       []call                  `json:"calls"`
	RateLimited []call                  `json:"prior_429,omitempty"`
	Labels      []target                `json:"targets"`
	Issues      []model.Issue           `json:"issues"`
	Counts      *counts                 `json:"counts,omitempty"`
	Matches     map[int]int             `json:"issue_to_target,omitempty"`
}

type group struct {
	ID      string  `json:"id"`
	Summary summary `json:"summary"`
	Rows    []row   `json:"cases"`
}

type agentSummary struct {
	Rounds         int      `json:"rounds"`
	MeanRounds     *float64 `json:"mean_rounds"`
	ToolCalls      int      `json:"tool_calls"`
	MeanTools      *float64 `json:"mean_tools"`
	ToolOk         int      `json:"tool_ok"`
	ToolNotFound   int      `json:"tool_not_found"`
	ToolOther      int      `json:"tool_other"`
	ToolSkipped    int      `json:"tool_skipped,omitempty"`
	MissRate       *float64 `json:"tool_miss_rate"`
	ZeroToolCases  int      `json:"zero_tool_cases"`
	DroppedContext int      `json:"dropped_context"`
	StopCompleted  int      `json:"stop_completed"`
	StopRoundLimit int      `json:"stop_round_limit"`
	StopToolLimit  int      `json:"stop_tool_limit"`
	StopBudget     int      `json:"stop_budget"`
	StopError      int      `json:"stop_error"`
}

type summary struct {
	Success     int               `json:"success"`
	Failed      int               `json:"failed"`
	Estimated   int               `json:"estimated_prompt"`
	Snippets    int               `json:"snippets"`
	Cheap       int               `json:"cheap_calls"`
	Flagship    int               `json:"flagship_calls"`
	Escalations int               `json:"escalations"`
	RateLimited int               `json:"prior_429_count,omitempty"`
	Tokens      *model.TokenUsage `json:"usage"`
	Cost        *string           `json:"estimated_usd"`
	MeanCost    *string           `json:"mean_usd"`
	P50         int64             `json:"p50_us"`
	P95         int64             `json:"p95_us"`
	Quality     *quality          `json:"quality"`
	Agent       *agentSummary     `json:"agent,omitempty"`
}

func (g *group) aggregate(dry bool) {
	var times []int64
	var prices []*string
	var total counts
	s := summary{Tokens: &model.TokenUsage{}}
	var ag agentSummary
	hasAgent := false
	for _, v := range g.Rows {
		if v.Error == "" {
			s.Success++
		} else {
			s.Failed++
		}
		times = append(times, v.ElapsedUS)
		if v.Counts != nil {
			total.add(*v.Counts)
		}
		s.Estimated += v.Estimated
		s.RateLimited += len(v.RateLimited)
		if v.Retrieval != nil {
			s.Snippets += len(v.Retrieval.Selected)
		}
		caseTools := 0
		caseHasAgent := v.Agent != nil
		chunks := map[int]bool{}
		for _, c := range v.Calls {
			if chunks[c.Chunk] {
				s.Escalations++
			}
			chunks[c.Chunk] = true
			if c.Tier == "cheap" {
				s.Cheap++
			} else {
				s.Flagship++
			}
			prices = append(prices, c.Cost)
			if c.Usage == nil {
				s.Tokens = nil
			} else if s.Tokens != nil {
				s.Tokens.PromptTokens += c.Usage.PromptTokens
				s.Tokens.CompletionTokens += c.Usage.CompletionTokens
				s.Tokens.TotalTokens += c.Usage.TotalTokens
			}
			if tr := c.Agent; tr != nil {
				caseHasAgent = true
				ag.Rounds += len(tr.Rounds)
				if tr.DroppedContext {
					ag.DroppedContext++
				}
				switch tr.Stop {
				case "completed":
					ag.StopCompleted++
				case "round_limit":
					ag.StopRoundLimit++
				case "tool_limit":
					ag.StopToolLimit++
				case "budget":
					ag.StopBudget++
				default:
					ag.StopError++
				}
				for _, rd := range tr.Rounds {
					for _, tl := range rd.Tools {
						if tl.Status == "tool_limit" {
							ag.ToolSkipped++
							continue
						}
						ag.ToolCalls++
						caseTools++
						switch tl.Status {
						case "ok":
							ag.ToolOk++
						case "not_found":
							ag.ToolNotFound++
						default:
							ag.ToolOther++
						}
					}
				}
			}
		}
		if caseHasAgent {
			hasAgent = true
			if caseTools == 0 && v.Error == "" {
				ag.ZeroToolCases++
			}
		}
	}
	if hasAgent {
		ag.MeanRounds = fraction(ag.Rounds, len(g.Rows))
		ag.MeanTools = fraction(ag.ToolCalls, len(g.Rows))
		ag.MissRate = fraction(ag.ToolNotFound, ag.ToolCalls)
		s.Agent = &ag
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	if n := len(times); n > 0 {
		s.P50 = times[(n*50+99)/100-1]
		s.P95 = times[(n*95+99)/100-1]
	}
	if dry || len(prices) == 0 {
		s.Tokens = nil
	}
	if !dry {
		q := total.metrics()
		s.Quality = &q
		s.Cost = tokenreview.SumCosts(prices)
		if s.Cost != nil {
			v, _ := new(big.Rat).SetString(*s.Cost)
			mean := v.Quo(v, big.NewRat(int64(len(g.Rows)), 1)).FloatString(8)
			s.MeanCost = &mean
		}
	}
	g.Summary = s
}

func pct(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*(*v))
}
func avg(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f", *v)
}
func price(v *string) string {
	if v == nil {
		return "—"
	}
	return *v
}

func (e experiment) print() {
	fmt.Printf("# 审查评测 · %s / %s · %s\n\n", e.Cheap, e.Flagship, e.Prompt)
	fmt.Println("A 全量旗舰 · B 过滤旗舰 · C 过滤分级 · D 过滤分级 + Go AST · E 过滤分级 + PR Agent · F 静态 AST + PR Agent")
	if e.DryRun {
		fmt.Println("\n离线演练，仅测本地处理耗时、路由与输入估算。未调用模型，不计算质量或费用。")
	}
	fmt.Println("\n|组|成功/总数|成功样例规划输入|片段|普通/旗舰|升级|实测总 Token|估算 USD|均次 USD|P50 / P95 (ms)|")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, g := range e.Groups {
		s := g.Summary
		tokens := "—"
		if s.Tokens != nil {
			tokens = fmt.Sprint(s.Tokens.TotalTokens)
		}
		fmt.Printf("|%s|%d/%d|%d|%d|%d/%d|%d|%s|%s|%s|%.3f / %.3f|\n", g.ID, s.Success, len(g.Rows), s.Estimated, s.Snippets, s.Cheap, s.Flagship, s.Escalations, tokens, price(s.Cost), price(s.MeanCost), float64(s.P50)/1000, float64(s.P95)/1000)
	}
	if e.DryRun {
		return
	}
	for _, g := range e.Groups {
		if g.Summary.RateLimited > 0 {
			fmt.Printf("\n%s 组另有 %d 次早先的 HTTP 429，未返回用量，另列在 prior_429，表内仅统计最终尝试。\n", g.ID, g.Summary.RateLimited)
		}
	}
	fmt.Println("\n|组|TP / FP / FN|Precision|Recall|F1|高危召回|行定位准确率|")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
	for _, g := range e.Groups {
		q := g.Summary.Quality
		fmt.Printf("|%s|%d / %d / %d|%s|%s|%s|%s|%s|\n", g.ID, q.TP, q.FP, q.FN, pct(q.Precision), pct(q.Recall), pct(q.F1), pct(q.HighRecall), pct(q.LineAccuracy))
	}
	hasAgent := false
	for _, g := range e.Groups {
		if g.Summary.Agent != nil {
			hasAgent = true
			break
		}
	}
	if hasAgent {
		fmt.Println("\n|组|总轮数 (均轮)|工具次数 (均次)|命中 / 未找到 / 其他 (未命中率)|零工具例|正常完成 / 轮限 / 工具限 / 预算 / 失败|丢弃上下文|")
		fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
		for _, g := range e.Groups {
			a := g.Summary.Agent
			if a == nil {
				continue
			}
			fmt.Printf("|%s|%d (%s)|%d (%s)|%d / %d / %d (%s)|%d|%d / %d / %d / %d / %d|%d|\n",
				g.ID, a.Rounds, avg(a.MeanRounds), a.ToolCalls, avg(a.MeanTools),
				a.ToolOk, a.ToolNotFound, a.ToolOther, pct(a.MissRate),
				a.ZeroToolCases, a.StopCompleted, a.StopRoundLimit, a.StopToolLimit, a.StopBudget, a.StopError, a.DroppedContext)
		}
	}
	fmt.Println("\n按目标文件、精确行和问题描述一对一计分。失败样例的目标计为漏检。— 表示未知或分母为零。")
}

func saveJSON(name string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(name, append(b, '\n'), 0600)
}
