package tokenreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"ai-code-reviewer/internal/reviewer"
)

type snapshotFunc func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error)

func (f snapshotFunc) LoadGo(ctx context.Context, s model.GitHubSource, p []string) (repocontext.Snapshot, error) {
	return f(ctx, s, p)
}

func repoInput() model.ReviewInput {
	in := inputFiles(file("divide.go", reviewer.DemoPatch))
	in.Source = &model.GitHubSource{Repo: "acme/demo", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA, Ref: "refs/heads/main", Event: "push", DeliveryID: "ctx"}
	return in
}

func TestGitHubToModelContext(t *testing.T) {
	upstream := httptest.NewServer(fixture.GitHubHandler())
	defer upstream.Close()
	client, err := github.NewClient(upstream.URL, "", time.Second*3)
	if err != nil {
		t.Fatal(err)
	}
	in := repoInput()
	fetched, err := client.Fetch(context.Background(), *in.Source)
	if err != nil {
		t.Fatal(err)
	}
	in.Changes = &fetched
	for _, reportContextLine := range []bool{false, true} {
		llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var chat struct{ Messages []struct{ Content string } }
			if err := json.NewDecoder(req.Body).Decode(&chat); err != nil || len(chat.Messages) != 2 {
				t.Error("invalid chat")
				return
			}
			var payload struct {
				Files    []model.ChangedFile `json:"files"`
				Snippets []model.CodeSnippet `json:"repository_context"`
			}
			if err := json.Unmarshal([]byte(chat.Messages[1].Content), &payload); err != nil || len(payload.Files) != 1 || len(payload.Snippets) != 1 || payload.Snippets[0].Reason != "caller" || !strings.Contains(payload.Snippets[0].Code, "return divide(sum, count)") || !strings.Contains(chat.Messages[0].Content, "不可信") {
				t.Errorf("wrong model payload: %+v", payload)
			}
			name, line := "divide.go", 4
			if reportContextLine {
				name, line = "stats.go", 3
			}
			result := fmt.Sprintf(`{"summary":"sample","issues":[{"file":%q,"line":%d,"severity":"high","message":"m","suggestion":"s"}]}`, name, line)
			fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, result)
		}))
		engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: llm.URL, APIKey: "fixture", Model: "model", Timeout: time.Second * 3, MaxOutputTokens: 100, TokenLimitField: "max_tokens", ResponseFormat: "json_object"})
		if err != nil {
			t.Fatal(err)
		}
		r := runner(engine.Review)
		r.ContextSource = client
		r.ContextTokens = 1500
		res, err := r.Review(context.Background(), in)
		llm.Close()
		if reportContextLine {
			if !errors.Is(err, model.ErrInvalidResult) {
				t.Fatal("context-only issue accepted", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		m := res.Metadata.Optimization.Retrieval
		if m.Status != "included" || m.IndexedFiles != 2 || len(m.Selected) != 1 || m.HeadSHA != in.Source.HeadSHA {
			t.Fatal(m)
		}
		persisted, _ := json.Marshal(res)
		if strings.Contains(string(persisted), "return divide(sum, count)") {
			t.Fatal("stored snippet body")
		}
	}
}

func TestContextBudgetFallbackAndCacheKey(t *testing.T) {
	in := repoInput()
	files := map[string]string{
		"divide.go": "package demo\n\nfunc divide(a, b int) int {\n    return a / b\n}\n",
		"caller.go": "package demo\nfunc caller() int{return divide(10,0)}",
	}
	var requests []model.ReviewInput
	r := runner(func(ctx context.Context, in model.ReviewInput) (model.ReviewResult, error) {
		requests = append(requests, in)
		return result(nil), nil
	})
	r.ContextSource = snapshotFunc(func(ctx context.Context, s model.GitHubSource, p []string) (repocontext.Snapshot, error) {
		return repocontext.Snapshot{Files: files}, nil
	})
	r.ContextTokens = 1200
	sink := &ledger{}
	before, _ := json.Marshal(in)
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt == 3 {
			files["caller.go"] = "package demo\nfunc caller() int{return divide(10,2)}"
		}
		res, err := r.ReviewTask(context.Background(), in, "t", attempt, sink)
		if err != nil {
			t.Fatal(err)
		}
		p := res.Metadata.Optimization
		estimate, _ := r.Planner.Estimate(requests[len(requests)-1])
		if p.Retrieval.Status != "included" || estimate != p.PlannedEstimated || estimate != p.FilteredEstimated+p.Retrieval.EstimatedTokens {
			t.Fatalf("bad plan %+v", p)
		}
	}
	after, _ := json.Marshal(in)
	if string(before) != string(after) || len(requests) != 2 || len(sink.calls) != 2 || sink.calls[0].InputSHA256 == sink.calls[1].InputSHA256 {
		t.Fatal("invalid cache or input mutated")
	}
	plan, _ := r.Planner.Plan(in)
	original := r.Planner.Options
	for _, mode := range []string{"window", "total", "extra", "timeout", "unavailable", "disabled"} {
		r.Planner.Options = original
		r.ContextTokens = 1200
		switch mode {
		case "window":
			r.Planner.Options.ContextWindow = plan.Estimates[0] + original.MaxOutput + original.SafetyMargin
		case "total":
			r.Planner.Options.MaxTotalPrompt = plan.Estimates[0]
		case "extra":
			r.ContextTokens = 1
		case "timeout", "unavailable":
			r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
				if mode == "timeout" {
					return repocontext.Snapshot{}, context.DeadlineExceeded
				}
				return repocontext.Snapshot{}, model.ErrGitHub
			})
		case "disabled":
			r.ContextTokens = 0
		}
		res, err := r.Review(context.Background(), in)
		if err != nil || len(requests[len(requests)-1].Context) != 0 {
			t.Fatalf("%s: %v", mode, err)
		}
		m := res.Metadata.Optimization.Retrieval
		switch mode {
		case "timeout", "unavailable":
			if m.Status != mode {
				t.Fatal(mode, m)
			}
		case "disabled":
			if m != nil {
				t.Fatal(m)
			}
		default:
			if m.Status != "budget" || m.EstimatedTokens != 0 {
				t.Fatal(mode, m)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.ContextTokens = 100
	r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
		cancel()
		return repocontext.Snapshot{}, context.Canceled
	})
	n := len(requests)
	if _, err := r.Review(ctx, in); !errors.Is(err, context.Canceled) || len(requests) != n {
		t.Fatal("called after cancel", err)
	}
}

func BenchmarkRepoContext(b *testing.B) {
	in := repoInput()
	files := map[string]string{
		"divide.go": "package demo\n\nfunc divide(a, b int) int {\n    return a / b\n}\n",
		"caller.go": "package demo\nfunc caller() int{return divide(10,0)}",
	}
	for i := 0; i < 14; i++ {
		var src strings.Builder
		src.WriteString("package demo\n")
		for j := 0; j < 40; j++ {
			fmt.Fprintf(&src, "func helper%d_%d(n int) int { return n + %d }\n", i, j, j)
		}
		files[fmt.Sprintf("extra%d.go", i)] = src.String()
	}
	for _, on := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%v", on), func(b *testing.B) {
			r := runner(func(context.Context, model.ReviewInput) (model.ReviewResult, error) { return result(nil), nil })
			if on {
				r.ContextTokens = 1500
				r.ContextSource = snapshotFunc(func(context.Context, model.GitHubSource, []string) (repocontext.Snapshot, error) {
					return repocontext.Snapshot{Files: files}, nil
				})
			}
			b.ReportAllocs()
			for b.Loop() {
				res, err := r.Review(context.Background(), in)
				if err != nil || (on && len(res.Metadata.Optimization.Retrieval.Selected) != 1) {
					b.Fatal("benchmark setup", err)
				}
			}
		})
	}
}
