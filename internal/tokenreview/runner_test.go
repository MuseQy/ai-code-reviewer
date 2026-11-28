package tokenreview_test

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type nextFunc func(context.Context, model.ReviewInput) (model.ReviewResult, error)

func (f nextFunc) Review(ctx context.Context, in model.ReviewInput) (model.ReviewResult, error) {
	return f(ctx, in)
}

type ledger struct {
	mu            sync.Mutex
	calls         []model.CallRecord
	failBegin     bool
	finishContext error
}

func (l *ledger) BeginCall(ctx context.Context, c model.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failBegin {
		return model.ErrPersistence
	}
	l.calls = append(l.calls, c)
	return nil
}
func (l *ledger) FinishCall(ctx context.Context, c model.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finishContext = ctx.Err()
	for i := len(l.calls) - 1; i >= 0; i-- {
		if l.calls[i].TaskID == c.TaskID && l.calls[i].Attempt == c.Attempt && l.calls[i].Chunk == c.Chunk && l.calls[i].Tier == c.Tier {
			l.calls[i] = c
			return nil
		}
	}
	l.calls = append(l.calls, c)
	return nil
}
func (l *ledger) FindSucceededCall(_ context.Context, taskID, inputSHA256, tier, policyVersion, promptVersion string) (model.CallRecord, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.calls) - 1; i >= 0; i-- {
		c := l.calls[i]
		if c.TaskID == taskID && c.Status == "succeeded" && c.Tier == tier &&
			c.InputSHA256 == inputSHA256 && c.PolicyVersion == policyVersion &&
			c.Metadata.PromptVersion == promptVersion && c.CachedResult != nil {
			return c, true, nil
		}
	}
	return model.CallRecord{}, false, nil
}
func result(usage *model.TokenUsage) model.ReviewResult {
	return model.ReviewResult{Summary: "fixture", Issues: []model.Issue{}, Metadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "test", Usage: usage}}
}
func runner(next nextFunc) *tokenreview.Runner {
	return &tokenreview.Runner{Planner: planner(), Next: next, FinalizeTimeout: time.Second}
}

func TestNoCallOnFilteredOrBudgetOrIntentFailure(t *testing.T) {
	for _, mode := range []string{"filtered", "budget", "intent", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) { calls++; return result(nil), nil })
			in := inputFiles(file("a.go", "@@ -1 +1 @@\n-a\n+b"))
			sink := &ledger{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "filtered":
				in.Changes.Files[0].Path = "a.json"
			case "budget":
				r.Planner.Options.MaxTotalPrompt = 1
			case "intent":
				sink.failBegin = true
			case "canceled":
				cancel()
			}
			res, err := r.ReviewTask(ctx, in, "test", 1, sink)
			if calls != 0 {
				t.Fatal("provider called before full plan/intent")
			}
			if mode == "filtered" {
				if err != nil || res.Metadata.Optimization.ChunkCount != 0 || res.Metadata.Usage != nil {
					t.Fatal(res, err)
				}
			} else if err == nil {
				t.Fatal("expected failure")
			}
		})
	}
}

func TestPartialFailureKeepsUsageAndStops(t *testing.T) {
	p := planner()
	p.Options.ContextWindow = 2300
	in := inputFiles(file("a.go", "@@ -1 +1 @@\n-a\n+b"), file("b.go", "@@ -1 +1 @@\n-a\n+b"), file("c.go", "@@ -1 +1 @@\n-a\n+b"))
	// 明确用每次完整调用估算的上限，强制三个独立块。
	unit := inputFiles(in.Changes.Files[0])
	unit.Changes.Files[0].AddedLines = []int{1}
	n, _ := p.Estimate(unit)
	p.Options.ContextWindow = n + 150
	calls := 0
	sink := &ledger{}
	r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
		calls++
		if calls == 2 {
			return result(&model.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}), model.ErrInvalidResult
		}
		return result(nil), nil
	})
	r.Planner = p
	_, err := r.ReviewTask(context.Background(), in, "task", 2, sink)
	if !errors.Is(err, model.ErrInvalidResult) || calls != 2 || len(sink.calls) != 2 || sink.calls[1].Status != "failed" || sink.calls[1].Metadata.Usage.TotalTokens != 12 {
		t.Fatalf("err=%v calls=%+v", err, sink.calls)
	}
	if sink.calls[0].Metadata.Usage != nil {
		t.Fatal("unknown usage became zero")
	}
}

func TestCancellationStillFinalizesFact(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &ledger{}
	r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
		cancel()
		return result(nil), context.Canceled
	})
	_, err := r.ReviewTask(ctx, model.ReviewInput{Code: "x"}, "task", 1, sink)
	if !errors.Is(err, context.Canceled) || sink.finishContext != nil || len(sink.calls) != 1 || sink.calls[0].Status != "failed" {
		t.Fatal("cancellation lost bounded finalization")
	}
}

func TestKnownUsageAndUnknownCost(t *testing.T) {
	r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
		return result(&model.TokenUsage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}), nil
	})
	r.Pricing = model.Pricing{Model: "test", Version: "fixture-not-market-price", InputPerMillion: "2.5", OutputPerMillion: "10"}
	res, err := r.Review(context.Background(), model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Metadata.Usage.TotalTokens != 120 || res.Metadata.Optimization.CostUSD == nil || *res.Metadata.Optimization.CostUSD != "0.00045000" {
		t.Fatal(res.Metadata)
	}
	r.Pricing.Model = "different-model"
	res, err = r.Review(context.Background(), model.ReviewInput{Code: "x"})
	if err != nil || res.Metadata.Optimization.CostUSD != nil {
		t.Fatal("model mismatch must not invent cost")
	}
}

func TestUnknownChunkDoesNotHideKnownLedgerUsage(t *testing.T) {
	p := planner()
	in := inputFiles(file("a.go", "@@ -1 +1 @@\n-a\n+b"), file("b.go", "@@ -1 +1 @@\n-a\n+b"))
	unit := inputFiles(in.Changes.Files[0])
	unit.Changes.Files[0].AddedLines = []int{1}
	n, _ := p.Estimate(unit)
	p.Options.ContextWindow = n + p.Options.MaxOutput + p.Options.SafetyMargin
	calls := 0
	sink := &ledger{}
	r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
		calls++
		if calls == 1 {
			return result(&model.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}), nil
		}
		return result(nil), nil
	})
	r.Planner = p
	res, err := r.ReviewTask(context.Background(), in, "task", 1, sink)
	if err != nil || calls != 2 || res.Metadata.Usage != nil || res.Metadata.Optimization.CostUSD != nil || sink.calls[0].Metadata.Usage.TotalTokens != 12 || sink.calls[1].Metadata.Usage != nil {
		t.Fatalf("unknown usage semantics: result=%+v calls=%+v err=%v", res.Metadata, sink.calls, err)
	}
}

func TestConcurrentChunksBoundedAndDeterministic(t *testing.T) {
	p := planner()
	in := inputFiles(
		file("a.go", "@@ -1 +1 @@\n-a\n+b"),
		file("b.go", "@@ -1 +1 @@\n-a\n+b"),
		file("c.go", "@@ -1 +1 @@\n-a\n+b"),
		file("d.go", "@@ -1 +1 @@\n-a\n+b"),
	)
	unit := inputFiles(in.Changes.Files[0])
	unit.Changes.Files[0].AddedLines = []int{1}
	n, _ := p.Estimate(unit)
	p.Options.ContextWindow = n + p.Options.MaxOutput + p.Options.SafetyMargin

	var active, maxActive atomic.Int32
	sink := &ledger{}
	r := runner(func(_ context.Context, chunk model.ReviewInput) (model.ReviewResult, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		active.Add(-1)
		path := chunk.Changes.Files[0].Path
		return model.ReviewResult{
			Summary: "ok " + path,
			Issues:  []model.Issue{{File: path, Severity: "low", Line: 1, Message: "msg " + path, Suggestion: "fix"}},
			Metadata: model.ReviewMetadata{
				Provider: "openai-compatible", Model: "test", PromptVersion: "v2",
				Usage: &model.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			},
		}, nil
	})
	r.Planner = p
	r.MaxConcurrency = 3
	r.RequestMetadata = model.ReviewMetadata{Provider: "openai-compatible", Model: "test", PromptVersion: "v2"}

	res, err := r.ReviewTask(context.Background(), in, "task-concurrent", 1, sink)
	if err != nil {
		t.Fatal(err)
	}
	if maxActive.Load() < 2 || maxActive.Load() > 3 {
		t.Fatalf("expected bounded concurrency in [2,3], got %d", maxActive.Load())
	}
	if len(res.Issues) != 4 || res.Issues[0].File != "a.go" || res.Issues[1].File != "b.go" || res.Issues[2].File != "c.go" || res.Issues[3].File != "d.go" {
		t.Fatalf("issues not deterministically ordered: %+v", res.Issues)
	}
	if res.Metadata.Usage == nil || res.Metadata.Usage.TotalTokens != 60 {
		t.Fatalf("unexpected aggregated usage: %+v", res.Metadata.Usage)
	}
}

func TestChunkCacheReusesSucceededChunksOnRetry(t *testing.T) {
	p := planner()
	in := inputFiles(
		file("a.go", "@@ -1 +1 @@\n-a\n+b"),
		file("b.go", "@@ -1 +1 @@\n-a\n+b"),
		file("c.go", "@@ -1 +1 @@\n-a\n+b"),
	)
	unit := inputFiles(in.Changes.Files[0])
	unit.Changes.Files[0].AddedLines = []int{1}
	n, _ := p.Estimate(unit)
	p.Options.ContextWindow = n + p.Options.MaxOutput + p.Options.SafetyMargin

	var failC atomic.Bool
	failC.Store(true)
	var apiCalls atomic.Int32
	sink := &ledger{}
	r := runner(func(_ context.Context, chunk model.ReviewInput) (model.ReviewResult, error) {
		apiCalls.Add(1)
		path := chunk.Changes.Files[0].Path
		if path == "c.go" && failC.Load() {
			return result(nil), model.ErrUpstreamBusy
		}
		return model.ReviewResult{
			Summary: "ok " + path,
			Issues:  []model.Issue{{File: path, Severity: "medium", Line: 1, Message: fmt.Sprintf("issue in %s", path), Suggestion: "fix"}},
			Metadata: model.ReviewMetadata{
				Provider: "openai-compatible", Model: "test", PromptVersion: "v2",
				Usage: &model.TokenUsage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120},
			},
		}, nil
	})
	r.Planner = p
	r.RequestMetadata = model.ReviewMetadata{Provider: "openai-compatible", Model: "test", PromptVersion: "v2"}

	// Attempt 1：a.go 和 b.go 成功并缓存结果，c.go 遇限流失败。
	if _, err := r.ReviewTask(context.Background(), in, "task-retry-cache", 1, sink); !errors.Is(err, model.ErrUpstreamBusy) {
		t.Fatalf("expected ErrUpstreamBusy on attempt 1, got %v", err)
	}
	if apiCalls.Load() != 3 {
		t.Fatalf("expected 3 API calls on attempt 1, got %d", apiCalls.Load())
	}

	// Attempt 2：a.go 和 b.go 命中缓存（0 次新 LLM 调用），仅 c.go 重新请求一次！
	failC.Store(false)
	res, err := r.ReviewTask(context.Background(), in, "task-retry-cache", 2, sink)
	if err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}
	if apiCalls.Load() != 4 {
		t.Fatalf("expected only 1 extra API call (total 4) due to chunk cache, got %d", apiCalls.Load())
	}
	if len(res.Issues) != 3 || res.Issues[0].File != "a.go" || res.Issues[1].File != "b.go" || res.Issues[2].File != "c.go" {
		t.Fatalf("expected all 3 issues merged cleanly, got %+v", res.Issues)
	}
}
