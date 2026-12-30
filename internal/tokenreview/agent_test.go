package tokenreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

const agentReport = `{"summary":"示例报告","issues":[{"file":"divide.go","line":4,"severity":"high","message":"count 为 0 时会发生除零","suggestion":"调用前校验 count"}]}`

type agentRequest struct {
	Model    string
	Tools    []agent.Definition
	Format   json.RawMessage `json:"response_format"`
	Messages []struct {
		Role, Content string
		ToolID        string                `json:"tool_call_id"`
		Calls         []struct{ ID string } `json:"tool_calls"`
	}
}

func pullRequest() model.ReviewInput {
	in := repoInput()
	in.Source.Event = "pull_request"
	in.Source.Action = "opened"
	in.Source.PRNumber = 7
	return in
}

func agentRunner(t *testing.T, respond func(http.ResponseWriter, agentRequest)) *tokenreview.Runner {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req agentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		respond(w, req)
	}))
	t.Cleanup(srv.Close)
	engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: srv.URL, APIKey: "fixture", Model: "test", Timeout: 4 * time.Second, MaxOutputTokens: 100, TokenLimitField: "max_tokens", ResponseFormat: "json_object"})
	if err != nil {
		t.Fatal(err)
	}
	return &tokenreview.Runner{Planner: planner(), Next: engine, FinalizeTimeout: time.Second,
		Agent:           agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 6, MaxTokens: 100000},
		RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "test", PromptVersion: reviewer.PromptVersion},
		Pricing:         model.Pricing{Model: "test", Version: "test", InputPerMillion: "1", OutputPerMillion: "2"}}
}

func tool(id, name, args string) string {
	return fmt.Sprintf(`{"type":"function","id":%q,"function":{"name":%q,"arguments":%q}}`, id, name, args)
}
func ask(w http.ResponseWriter, calls ...string) {
	fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"reasoning_content":"private scratch","tool_calls":[%s]}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`, strings.Join(calls, ","))
}
func answer(w http.ResponseWriter, report string) {
	fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`, report)
}

func TestPRAgentCrossFileReview(t *testing.T) {
	ctx := context.Background()
	gh := httptest.NewServer(fixture.GitHubHandler())
	defer gh.Close()
	client, err := github.NewClient(gh.URL, "", time.Second*3)
	if err != nil {
		t.Fatal(err)
	}
	in := pullRequest()
	changes, err := client.Fetch(ctx, *in.Source)
	if err != nil {
		t.Fatal(err)
	}
	in.Changes = &changes
	var calls, loads atomic.Int32
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		m := req.Messages
		switch calls.Add(1) {
		case 1:
			if len(req.Tools) != 7 || len(m) != 2 || req.Format != nil || !strings.Contains(m[0].Content, "不可信") || strings.Contains(m[1].Content, "Average") || loads.Load() != 0 {
				t.Error("unexpected initial context")
			}
			ask(w, tool("ref", "find_references", `{"symbol":"divide"}`))
		case 2:
			if len(m) != 4 || m[2].Role != "assistant" || len(m[2].Calls) != 1 || m[2].Calls[0].ID != "ref" || m[3].ToolID != "ref" || m[3].Role != "tool" || !strings.Contains(m[3].Content, "stats.go") {
				t.Error("missing reference")
			}
			ask(w, tool("fn", "get_function", `{"symbol":"Average"}`), tool("diff", "get_diff", `{}`))
		case 3:
			if len(m) != 7 || m[5].ToolID != "fn" || m[6].ToolID != "diff" || !strings.Contains(m[5].Content, "return divide(sum, count)") || !strings.Contains(m[6].Content, "divide.go") {
				t.Error("missing evidence")
			}
			answer(w, agentReport)
		default:
			t.Error("unexpected request")
		}
	})
	r.ContextSource = snapshotFunc(func(ctx context.Context, src model.GitHubSource, paths []string) (repocontext.Snapshot, error) {
		loads.Add(1)
		return client.LoadGo(ctx, src, paths)
	})
	sink := &ledger{}
	res, err := r.ReviewTask(ctx, in, "pr", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	a := res.Metadata.Optimization.Agent
	if a == nil || a.Rounds != 3 || a.ToolCalls != 3 || loads.Load() != 1 || len(sink.calls) != 1 || len(res.Issues) != 1 || res.Issues[0].Line != 4 {
		t.Fatal(a, res, sink.calls)
	}
	c := sink.calls[0]
	trace := c.Metadata.Agent
	if trace.Stop != "completed" || len(trace.Rounds) != 3 || trace.Rounds[0].Tools[0].Path != "stats.go" || c.EstimatedPrompt != a.EstimatedPrompt || c.CostUSD == nil || *c.CostUSD != "0.00005800" || res.Metadata.Usage.TotalTokens != 49 {
		t.Fatal(c)
	}
	persisted, _ := json.Marshal(c)
	for _, secret := range []string{"return divide(sum, count)", "private scratch", "Average", "tool_call_id"} {
		if strings.Contains(string(persisted), secret) {
			t.Fatal("tool content persisted", secret)
		}
	}
	cached, err := r.ReviewTask(ctx, in, "pr", 2, sink)
	if err != nil || cached.Metadata.Optimization.Agent.CachedChunks != 1 || cached.Metadata.Optimization.Agent.Rounds != 0 || calls.Load() != 3 || loads.Load() != 1 {
		t.Fatal(err, cached)
	}
	t.Logf("模拟 PR #%d · %d 轮 · find_references → get_function + get_diff · %s:%d · %d 次快照加载", in.Source.PRNumber, a.Rounds, res.Issues[0].File, res.Issues[0].Line, loads.Load())
}

func TestAgentLimitsAndInvalidResponses(t *testing.T) {
	for _, mode := range []string{"round_limit", "tool_limit", "budget", "no_budget", "invalid_location", "malformed", "forced_calls", "unknown_usage", "unknown_tool", "cancel", "timeout", "manual", "disabled", "push", "direct"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in := pullRequest()
			var calls atomic.Int32
			r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
				n := calls.Add(1)
				if mode == "manual" || mode == "disabled" || mode == "push" || mode == "budget" {
					if len(req.Tools) != 0 || req.Format == nil {
						t.Error("tools should be disabled")
					}
					answer(w, `{"summary":"ok","issues":[]}`)
					return
				}
				if n == 1 {
					one := tool("1", "get_file", `{"path":"stats.go"}`)
					switch mode {
					case "direct":
						answer(w, agentReport)
					case "malformed":
						ask(w, one, one)
					case "unknown_tool":
						ask(w, tool("1", "delete_unknown", `{}`))
					case "tool_limit":
						ask(w, one, tool("2", "get_diff", `{}`))
					default:
						ask(w, one)
					}
					return
				}
				if (mode == "round_limit" || mode == "tool_limit") && (len(req.Tools) != 0 || req.Format == nil) {
					t.Error("expected final-only request")
				}
				last := req.Messages[len(req.Messages)-1].Content
				switch mode {
				case "unknown_tool":
					if !strings.Contains(last, "denied") {
						t.Error(last)
					}
				case "tool_limit":
					if !strings.Contains(last, "tool_limit") {
						t.Error(last)
					}
				case "timeout":
					if !strings.Contains(last, "timeout") {
						t.Error(last)
					}
				case "forced_calls":
					ask(w, tool("2", "get_diff", `{}`))
					return
				case "invalid_location":
					answer(w, strings.Replace(agentReport, "divide.go", "stats.go", 1))
					return
				case "unknown_usage":
					fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, agentReport)
					return
				}
				answer(w, agentReport)
			})
			r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
				if mode == "cancel" {
					cancel()
				}
				return repocontext.Snapshot{}, context.DeadlineExceeded
			})
			switch mode {
			case "manual":
				in = model.ReviewInput{Code: "x"}
			case "push":
				in = repoInput()
			case "disabled":
				r.Agent.Enabled = false
			case "round_limit", "forced_calls":
				r.Agent.MaxRounds = 2
			case "tool_limit":
				r.Agent.MaxTools = 1
			case "no_budget":
				r.Agent.MaxTokens = 1
			case "budget":
				plan, _ := r.Planner.Plan(in)
				r.Agent.MaxTokens = plan.Estimates[0] + r.Planner.Options.MaxOutput
			}
			sink := &ledger{}
			res, err := r.ReviewTask(ctx, in, "pr", 1, sink)
			switch mode {
			case "no_budget":
				if !errors.Is(err, model.ErrTokenBudget) || calls.Load() != 0 || len(sink.calls) != 0 {
					t.Fatal(err)
				}
				return
			case "cancel":
				if !errors.Is(err, context.Canceled) || calls.Load() != 1 || sink.calls[0].Metadata.Usage.TotalTokens != 12 {
					t.Fatal(err)
				}
				return
			case "malformed", "invalid_location", "forced_calls":
				if !errors.Is(err, model.ErrInvalidResult) || sink.calls[0].Status != "failed" || sink.calls[0].Metadata.Usage == nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			trace := sink.calls[0].Metadata.Agent
			switch mode {
			case "manual", "push", "disabled":
				if trace != nil || res.Metadata.Optimization.Agent != nil {
					t.Fatal("unexpected agent")
				}
			case "unknown_usage":
				if res.Metadata.Usage != nil || sink.calls[0].CostUSD != nil || trace.Rounds[0].Usage == nil {
					t.Fatal("partial usage reported as total")
				}
			case "round_limit", "tool_limit", "budget":
				if trace.Stop != mode {
					t.Fatal(trace)
				}
			case "direct":
				if calls.Load() != 1 || res.Metadata.Optimization.Agent.ToolCalls != 0 {
					t.Fatal(trace)
				}
			}
		})
	}
}

func TestAgentParallelChunksShareBudget(t *testing.T) {
	in := pullRequest()
	in.Changes.Files = nil
	for i := 0; i < 4; i++ {
		// 单块仍能容下工具定义，两个完整 hunk 同时放入会超窗。
		in.Changes.Files = append(in.Changes.Files, file(fmt.Sprintf("file%d.go", i), "@@ -1 +1 @@\n-x\n+"+strings.Repeat("a", 5000)))
	}
	var loads atomic.Int32
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		if len(req.Tools) > 0 && len(req.Messages) == 2 {
			ask(w, tool("q", "search_code", `{"query":"example"}`))
			return
		}
		answer(w, `{"summary":"ok","issues":[]}`)
	})
	r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
		loads.Add(1)
		return repocontext.Snapshot{Files: map[string]string{"lib.go": "package example"}}, nil
	})
	r.Planner.Options.ContextWindow = 11500
	r.Agent.MaxTools = 2
	r.Agent.MaxTokens = 64000
	r.MaxConcurrency = 4
	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), in, "parallel", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	m := res.Metadata.Optimization.Agent
	if len(sink.calls) != 4 || m.ToolCalls != 2 || loads.Load() != 1 || m.EstimatedPrompt+m.ReservedOutput > m.MaxTokens || m.EstimatedPrompt > r.Planner.Options.MaxTotalPrompt {
		t.Fatalf("ledger=%d metrics=%+v loads=%d", len(sink.calls), m, loads.Load())
	}
}

func TestAgentOversizedHistoryUsesReservedFinal(t *testing.T) {
	var calls atomic.Int32
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"content":%q,"tool_calls":[%s]}}]}`,
				strings.Repeat("x", 12000), tool("list", "get_diff", "{}"))
		case 2:
			if len(req.Messages) != 2 || len(req.Tools) != 0 || req.Format == nil || !strings.Contains(req.Messages[1].Content, "divide.go") {
				t.Error("unpaired or missing messages after context overflow")
			}
			answer(w, agentReport)
		default:
			t.Error("unexpected request")
		}
	})
	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), pullRequest(), "large", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	trace := sink.calls[0].Metadata.Agent
	if !trace.DroppedContext || trace.Stop != "budget" || len(trace.Rounds) != 2 || trace.Rounds[1].EstimatedPrompt != res.Metadata.Optimization.PlannedEstimated {
		t.Fatal(trace)
	}
}

func TestAgentEscalationKeepsLimitsAndIsolatesMessages(t *testing.T) {
	var requests atomic.Int32
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		switch requests.Add(1) {
		case 1:
			ask(w, tool("diff", "get_diff", `{}`))
		case 2:
			answer(w, "invalid")
		case 3:
			if len(req.Messages) != 2 || len(req.Tools) != 0 {
				t.Error("flagship inherited history or reset tool budget")
			}
			answer(w, agentReport)
		default:
			t.Error("extra call")
		}
	})
	r.Agent.MaxTools = 1
	policy := tokenreview.DefaultRoutingPolicy()
	policy.Enabled = true
	target := tokenreview.TierTarget{Reviewer: r.Next, OutputLimit: 100, RequestMetadata: r.RequestMetadata}
	r.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: target, Flagship: target}
	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), pullRequest(), "escalate", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	m := res.Metadata.Optimization.Agent
	if len(sink.calls) != 2 || !sink.calls[0].Escalated || sink.calls[1].Tier != model.ModelTierFlagship || m.Rounds != 3 || m.ToolCalls != 1 || res.Metadata.Usage.TotalTokens != 62 {
		t.Fatal(m, sink.calls)
	}
}

func TestAgentEscalationReservesFlagshipTools(t *testing.T) {
	t.Run("cheap_capped_flagship_keeps_reserved_tools", func(t *testing.T) {
		var reqNum atomic.Int32
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			switch reqNum.Add(1) {
			case 1:
				// Cheap 一次性发起 3 次工具调用；总上限 4 且预留 2 给旗舰，因此普通层只能执行 2 次，第 3 次返回 tool_limit。
				ask(w, tool("c1", "get_diff", `{}`), tool("c2", "get_diff", `{}`), tool("c3", "get_diff", `{}`))
			case 2:
				// Cheap 达到普通层上限进入收尾轮，验证第 3 个工具收到了 tool_limit，随后输出高危问题触发升级。
				if len(req.Tools) != 0 || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "tool_limit") {
					t.Errorf("expected cheap capped with tool_limit, got tools=%d last=%s", len(req.Tools), req.Messages[len(req.Messages)-1].Content)
				}
				answer(w, agentReport)
			case 3:
				// 升级到旗舰后仍保留完整 7 个工具，独立执行 2 次预留工具查证。
				if len(req.Messages) != 2 || len(req.Tools) != 7 {
					t.Errorf("expected flagship isolated with tools enabled, got msgs=%d tools=%d", len(req.Messages), len(req.Tools))
				}
				ask(w, tool("f1", "get_diff", `{}`), tool("f2", "get_diff", `{}`))
			case 4:
				// 旗舰用完 2 次预留工具（总计 4/4）后带完整证据收尾。
				if len(req.Tools) != 0 || len(req.Messages) != 5 {
					t.Errorf("expected flagship conclude with tool evidence, got msgs=%d tools=%d", len(req.Messages), len(req.Tools))
				}
				answer(w, agentReport)
			default:
				t.Errorf("unexpected extra request %d", reqNum.Load())
			}
		})
		r.Agent = agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 4, EscalationTools: 2, MaxTokens: 100000}
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		policy.EscalateOnHigh = true
		target := tokenreview.TierTarget{Reviewer: r.Next, OutputLimit: 100, RequestMetadata: r.RequestMetadata}
		r.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: target, Flagship: target}

		sink := &ledger{}
		res, err := r.ReviewTask(t.Context(), pullRequest(), "esc-reserve", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		m := res.Metadata.Optimization.Agent
		if len(sink.calls) != 2 || !sink.calls[0].Escalated || sink.calls[1].Tier != model.ModelTierFlagship {
			t.Fatalf("unexpected ledger calls: %+v", sink.calls)
		}
		if m.Rounds != 4 || m.ToolCalls != 4 || m.MaxTools != 4 || m.EscalationTools != 2 {
			t.Fatalf("unexpected agent metrics: %+v", m)
		}
		if len(sink.calls[1].Metadata.Agent.Rounds) != 2 || len(sink.calls[1].Metadata.Agent.Rounds[0].Tools) != 2 {
			t.Fatalf("expected flagship to execute 2 reserved tools, got %+v", sink.calls[1].Metadata.Agent)
		}
	})

	t.Run("unused_cheap_quota_flows_to_flagship", func(t *testing.T) {
		var reqNum atomic.Int32
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			switch reqNum.Add(1) {
			case 1:
				ask(w, tool("c1", "get_diff", `{}`))
			case 2:
				answer(w, agentReport) // Cheap 仅用 1 次就触发升级
			case 3:
				// 旗舰不仅有保底 2 次，还能复用普通层未用完的 1 次，共执行 3 次。
				ask(w, tool("f1", "get_diff", `{}`), tool("f2", "get_diff", `{}`), tool("f3", "get_diff", `{}`))
			case 4:
				for _, m := range req.Messages[3:] {
					if strings.Contains(m.Content, "tool_limit") {
						t.Errorf("flagship tool unexpectedly limited: %s", m.Content)
					}
				}
				answer(w, agentReport)
			default:
				t.Errorf("unexpected request %d", reqNum.Load())
			}
		})
		r.Agent = agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 4, EscalationTools: 2, MaxTokens: 100000}
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		policy.EscalateOnHigh = true
		target := tokenreview.TierTarget{Reviewer: r.Next, OutputLimit: 100, RequestMetadata: r.RequestMetadata}
		r.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: target, Flagship: target}

		sink := &ledger{}
		res, err := r.ReviewTask(t.Context(), pullRequest(), "esc-flow", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		if m := res.Metadata.Optimization.Agent; m.ToolCalls != 4 || m.EscalationTools != 2 {
			t.Fatalf("unexpected metrics: %+v", m)
		}
	})

	t.Run("no_escalation_path_uses_full_quota", func(t *testing.T) {
		var reqNum atomic.Int32
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			if reqNum.Add(1) == 1 {
				ask(w, tool("t1", "get_diff", `{}`), tool("t2", "get_diff", `{}`), tool("t3", "get_diff", `{}`), tool("t4", "get_diff", `{}`))
				return
			}
			for _, m := range req.Messages[3:] {
				if strings.Contains(m.Content, "tool_limit") {
					t.Errorf("single model should not withhold escalation reserve: %s", m.Content)
				}
			}
			answer(w, agentReport)
		})
		r.Agent = agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 4, EscalationTools: 2, MaxTokens: 100000}
		sink := &ledger{}
		res, err := r.ReviewTask(t.Context(), pullRequest(), "single-full", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		if m := res.Metadata.Optimization.Agent; m.ToolCalls != 4 || m.EscalationTools != 0 {
			t.Fatalf("expected full 4 tools with 0 active reserve, got %+v", m)
		}
	})
}

func TestAgentBudgetAwarePromptInjectedPerRound(t *testing.T) {
	var reqNum atomic.Int32
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		sys := req.Messages[0].Content
		switch reqNum.Add(1) {
		case 1:
			// Cheap 第 1 轮：总上限 6、旗舰预留 2 -> 普通层可用 4 次，MaxRounds=4 -> 3 轮可调工具。
			if !strings.Contains(sys, "剩余 4 次工具调用、3 轮可调工具") || !strings.Contains(sys, "禁止重复读取") {
				t.Errorf("unexpected cheap round 1 system prompt: %s", sys)
			}
			ask(w, tool("c1", "get_diff", `{}`))
		case 2:
			// Cheap 第 2 轮：已用 1 次 -> 剩余 3 次、2 轮可调工具。
			if !strings.Contains(sys, "剩余 3 次工具调用、2 轮可调工具") {
				t.Errorf("unexpected cheap round 2 system prompt: %s", sys)
			}
			answer(w, agentReport) // 检出 high 触发升级
		case 3:
			// 升级旗舰第 1 轮：总上限 6 - 已用 1 = 剩余 5 次、3 轮可调工具。
			if !strings.Contains(sys, "剩余 5 次工具调用、3 轮可调工具") {
				t.Errorf("unexpected flagship round 1 system prompt: %s", sys)
			}
			ask(w, tool("f1", "get_diff", `{}`), tool("f2", "get_diff", `{}`), tool("f3", "get_diff", `{}`), tool("f4", "get_diff", `{}`), tool("f5", "get_diff", `{}`))
		case 4:
			// 旗舰用完 5 次进入收尾轮：不再包含“当前工具配额”，切换为“工具调用已结束”。
			if strings.Contains(sys, "当前工具配额") || !strings.Contains(sys, "工具调用已结束") {
				t.Errorf("unexpected flagship conclude system prompt: %s", sys)
			}
			answer(w, agentReport)
		default:
			t.Errorf("unexpected request %d", reqNum.Load())
		}
	})
	r.Agent = agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 6, EscalationTools: 2, MaxTokens: 100000}
	policy := tokenreview.DefaultRoutingPolicy()
	policy.Enabled = true
	policy.EscalateOnHigh = true
	target := tokenreview.TierTarget{Reviewer: r.Next, OutputLimit: 100, RequestMetadata: r.RequestMetadata}
	r.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: target, Flagship: target}

	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), pullRequest(), "budget-prompt", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	if reqNum.Load() != 4 || res.Metadata.Optimization.Agent.ToolCalls != 6 {
		t.Fatalf("reqs=%d metrics=%+v", reqNum.Load(), res.Metadata.Optimization.Agent)
	}
}

func TestAgentDualTierAsymmetricOutputAndRuntimeBudget(t *testing.T) {
	// 场景 1：Cheap(Output=100) 与 Flagship(Output=400) 上限不同，Cheap 直接完成不应泄漏 300 预留额度，
	// 后续高危触发升级时应能精确利用剩余预算完成 Flagship 复审。
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			answer(w, agentReport) // Cheap 检出 high 问题触发升级
			return
		}
		answer(w, agentReport)
	}))
	defer srv.Close()
	cheapEng, _ := reviewer.NewCompatible(reviewer.Options{BaseURL: srv.URL, APIKey: "fixture", Model: "cheap-m", Timeout: 3 * time.Second, MaxOutputTokens: 100, TokenLimitField: "max_tokens", ResponseFormat: "json_object"})
	flagEng, _ := reviewer.NewCompatible(reviewer.Options{BaseURL: srv.URL, APIKey: "fixture", Model: "flag-m", Timeout: 3 * time.Second, MaxOutputTokens: 400, TokenLimitField: "max_tokens", ResponseFormat: "json_object"})

	in := pullRequest()
	p := planner()
	p.Options.MaxOutput = 400 // 取两档最大输出，与 cmd/worker 一致
	plan, err := p.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	// 总预算精确覆盖：Cheap 第 1 轮（含工具 schema）+ Flagship 升级第 1 轮（至少 base+400）。
	// 若 Cheap 未释放 400 而只释放 100（泄漏 300），此精确预算下的升级就会误报超限。
	policy := tokenreview.DefaultRoutingPolicy()
	policy.Enabled = true
	policy.EscalateOnHigh = true
	r := &tokenreview.Runner{
		Planner: p, FinalizeTimeout: time.Second,
		Agent: agent.Options{Enabled: true, MaxRounds: 3, MaxTools: 2, MaxTokens: plan.Estimates[0]*2 + 2200},
		Routing: &tokenreview.RoutingRunnerOptions{
			Policy:   policy,
			Cheap:    tokenreview.TierTarget{Reviewer: cheapEng, OutputLimit: 100, RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "cheap-m", PromptVersion: reviewer.PromptVersion}},
			Flagship: tokenreview.TierTarget{Reviewer: flagEng, OutputLimit: 400, RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "flag-m", PromptVersion: reviewer.PromptVersion}},
		},
	}
	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), in, "asym", 1, sink)
	if err != nil || len(sink.calls) != 2 || res.Metadata.Optimization.Routing.FinalTier != model.ModelTierFlagship {
		t.Fatalf("err=%v calls=%d res=%+v", err, len(sink.calls), res)
	}

	// 场景 2：升级时总预算确实不足，应返回 ErrRuntimeTokenBudget（同时兼容 ErrTokenBudget）。
	calls.Store(0)
	r.Agent.MaxTokens = plan.Estimates[0] + 400 // 仅够首轮收尾，不够再升级一次
	sink2 := &ledger{}
	_, err = r.ReviewTask(t.Context(), in, "asym-over", 1, sink2)
	if !errors.Is(err, model.ErrRuntimeTokenBudget) || !errors.Is(err, model.ErrTokenBudget) || len(sink2.calls) != 1 {
		t.Fatalf("expected ErrRuntimeTokenBudget after cheap call, got err=%v calls=%d", err, len(sink2.calls))
	}
}

func TestAgentStaticContextRespectsAgentMaxTokens(t *testing.T) {
	in := pullRequest()
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		answer(w, agentReport)
	})
	r.ContextTokens = 2000
	r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
		return repocontext.Snapshot{Files: map[string]string{
			"divide.go": "package demo\n\nfunc divide(a, b int) int {\n    return a / b\n}\n",
			"stats.go":  "package demo\nfunc Average(sum, count int) int { return divide(sum, count) }\n",
		}}, nil
	})
	plan, err := r.Planner.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	// 预算只够原始 Diff + Output，不够再加静态片段；静态检索应自动退回仅 Diff，不得让 Agent 启动报 ErrTokenBudget。
	r.Agent.MaxTokens = plan.Estimates[0] + plan.Metrics.OutputLimit
	sink := &ledger{}
	res, err := r.ReviewTask(t.Context(), in, "ctx-tight", 1, sink)
	if err != nil {
		t.Fatalf("static context broke agent budget: %v", err)
	}
	if res.Metadata.Optimization.Retrieval.Status != "budget" || len(res.Metadata.Optimization.Retrieval.Selected) != 0 {
		t.Fatalf("expected retrieval skipped by agent budget, got %+v", res.Metadata.Optimization.Retrieval)
	}
}

func TestAgentMarkdownFenceAndFailedRoundModelName(t *testing.T) {
	t.Run("accepts_single_json_fence_on_tool_round", func(t *testing.T) {
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			answer(w, "```json\n"+agentReport+"\n```")
		})
		res, err := r.ReviewTask(t.Context(), pullRequest(), "fence-ok", 1, &ledger{})
		if err != nil || len(res.Issues) != 1 {
			t.Fatalf("expected single fence unwrapped in agent mode: err=%v res=%+v", err, res)
		}
	})
	t.Run("rejects_prose_around_fence", func(t *testing.T) {
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			answer(w, "以下是审查结果：\n```json\n"+agentReport+"\n```")
		})
		if _, err := r.ReviewTask(t.Context(), pullRequest(), "fence-prose", 1, &ledger{}); !errors.Is(err, model.ErrInvalidResult) {
			t.Fatalf("expected ErrInvalidResult for prose+fence, got %v", err)
		}
	})
	t.Run("failed_round_does_not_mark_model_mixed", func(t *testing.T) {
		var calls atomic.Int32
		r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
			if calls.Add(1) == 1 {
				fmt.Fprintf(w, `{"model":"dated-model-2026","choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[%s]}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`,
					tool("d", "get_diff", `{}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		})
		sink := &ledger{}
		if _, err := r.ReviewTask(t.Context(), pullRequest(), "model-fail", 1, sink); err == nil {
			t.Fatal("expected error on round 2")
		}
		if len(sink.calls) != 1 || sink.calls[0].Metadata.Model != "dated-model-2026" {
			t.Fatalf("failed round overwrote model name: %+v", sink.calls)
		}
	})
}

func TestAgentConcurrentChunkFailureCancelsBlockedContextLoad(t *testing.T) {
	in := pullRequest()
	in.Changes.Files = []model.ChangedFile{
		file("a.go", "@@ -1 +1 @@\n-x\n+"+strings.Repeat("a", 5000)),
		file("b.go", "@@ -1 +1 @@\n-x\n+"+strings.Repeat("b", 5000)),
	}
	loadStarted := make(chan struct{})
	loadCanceled := make(chan struct{})
	r := agentRunner(t, func(w http.ResponseWriter, req agentRequest) {
		if strings.Contains(req.Messages[1].Content, "a.go") {
			ask(w, tool("g", "get_file", `{"path":"a.go"}`))
			return
		}
		<-loadStarted // 确保 a.go 已经进入阻塞加载后，b.go 再立即报错触发 errgroup 取消
		w.WriteHeader(http.StatusInternalServerError)
	})
	r.Planner.Options.ContextWindow = 11500
	r.MaxConcurrency = 2
	r.ContextTimeout = 5 * time.Second
	r.ContextSource = snapshotFunc(func(ctx context.Context, _ model.GitHubSource, _ []string) (repocontext.Snapshot, error) {
		close(loadStarted)
		<-ctx.Done()
		close(loadCanceled)
		return repocontext.Snapshot{}, ctx.Err()
	})
	started := time.Now()
	_, err := r.ReviewTask(t.Context(), in, "cancel-load", 1, &ledger{})
	if err == nil {
		t.Fatal("expected error")
	}
	select {
	case <-loadCanceled:
	case <-time.After(time.Second):
		t.Fatal("blocked LoadGo was not canceled by sibling chunk failure")
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("cancellation took too long: %s", time.Since(started))
	}
}
