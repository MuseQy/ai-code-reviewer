package tokenreview_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
)

func TestClassifyRoutingTiers(t *testing.T) {
	policy := tokenreview.DefaultRoutingPolicy()
	policy.Enabled = true

	t.Run("simple_diff_hits_cheap", func(t *testing.T) {
		in := inputFiles(file("pkg/math/add.go", "@@ -1 +1 @@\n-return a\n+return a + b"))
		d := tokenreview.Classify(policy, in, "mini", "pro")
		if d.InitialTier != model.ModelTierCheap || d.FinalTier != model.ModelTierCheap || len(d.Reasons) != 1 || d.Reasons[0] != "simple_change" {
			t.Fatalf("unexpected decision: %+v", d)
		}
	})

	t.Run("test_only_diff_hits_cheap_even_with_mutex", func(t *testing.T) {
		in := inputFiles(file("pkg/cache/cache_test.go", "@@ -1 +1 @@\n-var x int\n+var mu sync.Mutex"))
		d := tokenreview.Classify(policy, in, "mini", "pro")
		if d.InitialTier != model.ModelTierCheap || d.Reasons[0] != "test_only_change" {
			t.Fatalf("unexpected decision: %+v", d)
		}
	})

	t.Run("sensitive_path_hits_flagship", func(t *testing.T) {
		in := inputFiles(file("internal/auth/login.go", "@@ -1 +1 @@\n-return true\n+return ok"))
		d := tokenreview.Classify(policy, in, "mini", "pro")
		if d.InitialTier != model.ModelTierFlagship {
			t.Fatalf("expected flagship for auth path: %+v", d)
		}
	})

	t.Run("concurrency_keyword_hits_flagship", func(t *testing.T) {
		in := inputFiles(file("internal/worker/pool.go", "@@ -1 +1,3 @@\n-run()\n+go func() {\n+  run()\n+}()"))
		d := tokenreview.Classify(policy, in, "mini", "pro")
		if d.InitialTier != model.ModelTierFlagship {
			t.Fatalf("expected flagship for concurrency keyword: %+v", d)
		}
	})

	t.Run("file_count_threshold_hits_flagship", func(t *testing.T) {
		in := inputFiles(
			file("a.go", "@@ -1 +1 @@\n-a\n+b"),
			file("b.go", "@@ -1 +1 @@\n-a\n+b"),
			file("c.go", "@@ -1 +1 @@\n-a\n+b"),
		)
		d := tokenreview.Classify(policy, in, "mini", "pro")
		if d.InitialTier != model.ModelTierFlagship {
			t.Fatalf("expected flagship when files > MaxCheapFiles: %+v", d)
		}
	})

	t.Run("manual_code_simple_vs_complex", func(t *testing.T) {
		simple := tokenreview.Classify(policy, model.ReviewInput{File: "divide.go", Code: "func divide(a, b int) int { return a / b }"}, "mini", "pro")
		if simple.InitialTier != model.ModelTierCheap {
			t.Fatalf("expected cheap for simple manual code: %+v", simple)
		}
		large := tokenreview.Classify(policy, model.ReviewInput{File: "big.go", Code: strings.Repeat("x := 1\n", 90)}, "mini", "pro")
		if large.InitialTier != model.ModelTierFlagship {
			t.Fatalf("expected flagship for large manual code: %+v", large)
		}
	})
}

func TestRunnerRoutingTwoPriceTablesAndEscalation(t *testing.T) {
	cheapPrice := model.Pricing{Model: "mini-v1", Version: "p-cheap", InputPerMillion: "0.2", OutputPerMillion: "0.8"}
	flagshipPrice := model.Pricing{Model: "pro-v1", Version: "p-pro", InputPerMillion: "5.0", OutputPerMillion: "15.0"}

	makeRunner := func(policy tokenreview.RoutingPolicy, cheapFn, flagshipFn nextFunc) *tokenreview.Runner {
		return &tokenreview.Runner{
			Planner:         planner(),
			FinalizeTimeout: time.Second,
			Routing: &tokenreview.RoutingRunnerOptions{
				Policy: policy,
				Cheap: tokenreview.TierTarget{
					Reviewer:        cheapFn,
					Pricing:         cheapPrice,
					OutputLimit:     1024,
					RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "mini-v1", PromptVersion: "v2"},
				},
				Flagship: tokenreview.TierTarget{
					Reviewer:        flagshipFn,
					Pricing:         flagshipPrice,
					OutputLimit:     2048,
					RequestMetadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "pro-v1", PromptVersion: "v2"},
				},
			},
		}
	}

	t.Run("simple_hits_cheap_with_cheap_pricing", func(t *testing.T) {
		cheapCalls, flagshipCalls := 0, 0
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		r := makeRunner(policy,
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				cheapCalls++
				return model.ReviewResult{
					Summary: "cheap ok",
					Issues:  []model.Issue{},
					Metadata: model.ReviewMetadata{
						Provider: "openai-compatible", Model: "mini-v1", PromptVersion: "v2",
						Usage: &model.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
					},
				}, nil
			},
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				flagshipCalls++
				return model.ReviewResult{}, nil
			},
		)
		sink := &ledger{}
		// Includes filtered noise files so we also verify classification uses post-filter files.
		in := inputFiles(
			file("go.sum", "ignored"),
			file("vendor/a.go", "ignored"),
			file("pkg/util.go", "@@ -1 +1 @@\n-a\n+b"),
		)
		res, err := r.ReviewTask(context.Background(), in, "task-cheap", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		// 1000 * 0.2 / 1e6 + 100 * 0.8 / 1e6 = 0.00028000
		if cheapCalls != 1 || flagshipCalls != 0 || len(sink.calls) != 1 || sink.calls[0].Tier != model.ModelTierCheap {
			t.Fatalf("cheap=%d flagship=%d calls=%+v", cheapCalls, flagshipCalls, sink.calls)
		}
		if res.Metadata.Optimization.CostUSD == nil || *res.Metadata.Optimization.CostUSD != "0.00028000" {
			t.Fatalf("unexpected cheap cost: %+v", res.Metadata.Optimization)
		}
		if rt := res.Metadata.Optimization.Routing; rt == nil || rt.InitialTier != model.ModelTierCheap || rt.FinalTier != model.ModelTierCheap || rt.Escalated {
			t.Fatalf("unexpected routing decision: %+v", rt)
		}
	})

	t.Run("complex_hits_flagship_directly", func(t *testing.T) {
		cheapCalls, flagshipCalls := 0, 0
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		r := makeRunner(policy,
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				cheapCalls++
				return model.ReviewResult{}, nil
			},
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				flagshipCalls++
				return model.ReviewResult{
					Summary: "flagship ok",
					Issues:  []model.Issue{},
					Metadata: model.ReviewMetadata{
						Provider: "openai-compatible", Model: "pro-v1", PromptVersion: "v2",
						Usage: &model.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
					},
				}, nil
			},
		)
		sink := &ledger{}
		in := inputFiles(file("internal/auth/token.go", "@@ -1 +1 @@\n-a\n+b"))
		res, err := r.ReviewTask(context.Background(), in, "task-pro", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		// 1000 * 5.0 / 1e6 + 100 * 15.0 / 1e6 = 0.00650000
		if cheapCalls != 0 || flagshipCalls != 1 || len(sink.calls) != 1 || sink.calls[0].Tier != model.ModelTierFlagship {
			t.Fatalf("cheap=%d flagship=%d calls=%+v", cheapCalls, flagshipCalls, sink.calls)
		}
		if res.Metadata.Optimization.CostUSD == nil || *res.Metadata.Optimization.CostUSD != "0.00650000" {
			t.Fatalf("unexpected flagship cost: %+v", res.Metadata.Optimization)
		}
	})

	t.Run("cheap_invalid_output_escalates_to_flagship", func(t *testing.T) {
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		policy.EscalateOnInvalid = true
		r := makeRunner(policy,
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{
					Metadata: model.ReviewMetadata{
						Provider: "openai-compatible", Model: "mini-v1", PromptVersion: "v2",
						Usage: &model.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
					},
				}, model.ErrInvalidResult
			},
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{
					Summary: "flagship recovered",
					Issues:  []model.Issue{{Severity: "medium", Line: 1, Message: "flagship issue", Suggestion: "fix"}},
					Metadata: model.ReviewMetadata{
						Provider: "openai-compatible", Model: "pro-v1", PromptVersion: "v2",
						Usage: &model.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
					},
				}, nil
			},
		)
		sink := &ledger{}
		res, err := r.ReviewTask(context.Background(), model.ReviewInput{File: "simple.go", Code: "func f() {}"}, "task-esc", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		if len(sink.calls) != 2 {
			t.Fatalf("expected 2 ledger calls (cheap + flagship), got %+v", sink.calls)
		}
		if sink.calls[0].Tier != model.ModelTierCheap || sink.calls[0].Status != "failed" || !sink.calls[0].Escalated || sink.calls[0].EscalationReason != "invalid_model_output" {
			t.Fatalf("bad cheap call record: %+v", sink.calls[0])
		}
		if sink.calls[1].Tier != model.ModelTierFlagship || sink.calls[1].Status != "succeeded" || sink.calls[1].EscalatedFrom != model.ModelTierCheap {
			t.Fatalf("bad flagship call record: %+v", sink.calls[1])
		}
		// Total cost = 0.00028000 + 0.00650000 = 0.00678000
		if res.Metadata.Usage == nil || res.Metadata.Usage.TotalTokens != 2200 || res.Metadata.Model != "mixed" ||
			res.Metadata.Optimization.CostUSD == nil || *res.Metadata.Optimization.CostUSD != "0.00678000" {
			t.Fatalf("unexpected escalated totals: %+v", res.Metadata)
		}
		if rt := res.Metadata.Optimization.Routing; rt == nil || !rt.Escalated || rt.InitialTier != model.ModelTierCheap || rt.FinalTier != model.ModelTierFlagship {
			t.Fatalf("unexpected routing summary: %+v", rt)
		}
		if len(res.Issues) != 1 || res.Issues[0].Message != "flagship issue" {
			t.Fatalf("expected authoritative flagship issues: %+v", res.Issues)
		}
	})

	t.Run("cheap_high_severity_escalates_when_enabled", func(t *testing.T) {
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		policy.EscalateOnHigh = true
		r := makeRunner(policy,
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{
					Summary:  "cheap found high",
					Issues:   []model.Issue{{Severity: "high", Line: 1, Message: "cheap suspect", Suggestion: "check"}},
					Metadata: model.ReviewMetadata{Provider: "demo", Model: "mini-v1"},
				}, nil
			},
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{
					Summary:  "flagship verified",
					Issues:   []model.Issue{{Severity: "high", Line: 1, Message: "flagship confirmed", Suggestion: "fix"}},
					Metadata: model.ReviewMetadata{Provider: "demo", Model: "pro-v1"},
				}, nil
			},
		)
		sink := &ledger{}
		res, err := r.ReviewTask(context.Background(), model.ReviewInput{File: "divide.go", Code: "func d(a,b int) int { return a/b }"}, "task-high", 1, sink)
		if err != nil {
			t.Fatal(err)
		}
		if len(sink.calls) != 2 || sink.calls[0].Status != "succeeded" || !sink.calls[0].Escalated || sink.calls[0].EscalationReason != "high_severity_issue" {
			t.Fatalf("unexpected calls on high escalation: %+v", sink.calls)
		}
		if len(res.Issues) != 1 || res.Issues[0].Message != "flagship confirmed" {
			t.Fatalf("expected flagship verified issues, got %+v", res.Issues)
		}
	})

	t.Run("cheap_upstream_error_does_not_escalate", func(t *testing.T) {
		flagshipCalls := 0
		policy := tokenreview.DefaultRoutingPolicy()
		policy.Enabled = true
		r := makeRunner(policy,
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{}, model.ErrUpstream
			},
			func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				flagshipCalls++
				return model.ReviewResult{}, nil
			},
		)
		sink := &ledger{}
		_, err := r.ReviewTask(context.Background(), model.ReviewInput{File: "simple.go", Code: "x"}, "task-up", 1, sink)
		if !errors.Is(err, model.ErrUpstream) || flagshipCalls != 0 || len(sink.calls) != 1 || sink.calls[0].Escalated {
			t.Fatalf("upstream error must not escalate: err=%v flagshipCalls=%d calls=%+v", err, flagshipCalls, sink.calls)
		}
	})
}
