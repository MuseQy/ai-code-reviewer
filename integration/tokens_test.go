package integration_test

import (
	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/tokenreview"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// 真 PostgreSQL + 本机假 GitHub/LLM，验证分块、原始快照、报告与账本一起可查询。
func TestTokenPipelinePersistsCallsIncludingInvalidOutput(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "invalid_second_chunk"}[invalid], func(t *testing.T) {
			db, _ := isolatedDB(t)
			mustMigrate(t, db)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var sample model.ChangeSet
			data, err := os.ReadFile("../examples/token-diff.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &sample); err != nil {
				t.Fatal(err)
			}
			fake, err := fixture.TokenGitHubHandler(sample)
			if err != nil {
				t.Fatal(err)
			}
			gh := httptest.NewServer(fake)
			defer gh.Close()
			changes, err := github.NewClient(gh.URL, "", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var request struct {
					Limit    int                              `json:"max_completion_tokens"`
					Messages []struct{ Role, Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request.Limit != 1024 || len(request.Messages) != 2 {
					t.Error("wrong output budget/messages")
				}
				var chunk model.ChangeSet
				if len(request.Messages) == 2 {
					if err := json.Unmarshal([]byte(request.Messages[1].Content), &chunk); err != nil {
						t.Error(err)
					}
				}
				for _, f := range chunk.Files {
					if f.Path != "src/validate.go" {
						t.Error("filtered file reached LLM")
					}
				}
				content := `{"summary":"test fixture, not AI","issues":[]}`
				if invalid && n == 2 {
					content = "invalid JSON"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"model": "test", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
			}))
			defer llm.Close()
			engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: llm.URL, APIKey: "test-not-secret", Model: "test", Timeout: time.Second, MaxOutputTokens: 1024, TokenLimitField: "max_completion_tokens", ResponseFormat: "json_object"})
			if err != nil {
				t.Fatal(err)
			}
			runner := &tokenreview.Runner{Planner: tokenreview.Planner{Options: tokenreview.Options{ContextWindow: 6000, MaxOutput: 1024, SafetyMargin: 512, MaxChunks: 8, MaxTotalPrompt: 100000, Filter: true}, Estimate: reviewer.EstimatePrompt, EstimatorName: "byte-v1"}, Next: engine, FinalizeTimeout: time.Second, Pricing: model.Pricing{Model: "test", Version: "synthetic", InputPerMillion: "2.5", OutputPerMillion: "10"}}
			repo := repository.NewPostgres(db, 3*time.Second)
			task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Source: &model.GitHubSource{DeliveryID: "tokens-fixture", Event: "push", Repo: "acme/demo", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA, Ref: "refs/heads/main"}})
			if err != nil {
				t.Fatal(err)
			}
			scoped, err := repo.Claim(ctx, task.ID, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.NewWithChanges(scoped, runner, time.Second, changes).Process(ctx, task.ID)
			if invalid {
				if !errors.Is(err, model.ErrInvalidResult) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			stored, err := repo.GetByID(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 2 || len(stored.Calls) != 2 || len(stored.Changes.Files) != 3 {
				t.Fatalf("calls=%d ledger=%d changes=%+v", calls.Load(), len(stored.Calls), stored.Changes)
			}
			for i, c := range stored.Calls {
				if c.Attempt != 1 || c.Chunk != i+1 || c.Metadata.Usage == nil || c.Metadata.Usage.TotalTokens != 120 || c.CostUSD == nil || *c.CostUSD != "0.00045000" {
					t.Fatalf("bad call: %+v", c)
				}
			}
			if invalid {
				if stored.Status != "failed" || stored.Result != nil || stored.Calls[1].Status != "failed" {
					t.Fatalf("failure hidden: %+v", stored)
				}
			} else {
				if stored.Status != "completed" || stored.Result.Metadata.Usage.TotalTokens != 240 || stored.Result.Metadata.Optimization.ChunkCount != 2 || *stored.Result.Metadata.Optimization.CostUSD != "0.00090000" {
					t.Fatalf("bad result: %+v", stored.Result)
				}
			}
		})
	}
}

// 模拟崩溃：started 意图不伪装成成功；下一次 attempt 的记录不能覆盖前一次。
func TestTokenLedgerCrashAndLeaseFencing(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx := context.Background()
	repo := repository.NewPostgres(db, 3*time.Second)
	task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := repo.Claim(ctx, task.ID, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	one := model.CallRecord{TaskID: task.ID, Attempt: 1, Chunk: 1, Status: "started"}
	if err := first.BeginCall(ctx, one); err != nil {
		t.Fatal(err)
	}
	if err := first.BeginCall(ctx, one); err == nil {
		t.Fatal("duplicate intent accepted")
	}
	if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	two := one
	two.Chunk = 2
	if err := first.BeginCall(ctx, two); !errors.Is(err, model.ErrStateConflict) {
		t.Fatalf("expired attempt may start call: %v", err)
	}
	// 只用于故障实验，模拟 relay 恢复的状态；正式业务由 RecoverExpired 执行。
	if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET status='pending',lease_until=NULL WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	second, err := repo.Claim(ctx, task.ID, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	two = one
	two.Attempt = 2
	if err := second.BeginCall(ctx, two); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.GetByID(ctx, task.ID)
	if err != nil || len(stored.Calls) != 2 || stored.Calls[0].Status != "started" || stored.Calls[0].Metadata.Usage != nil {
		t.Fatal(stored, err)
	}
	// 旧调用允许补记自己的已发生事实，但不能写其他 attempt 或完成任务。
	one.Status = "failed"
	if err := first.FinishCall(ctx, one); err != nil {
		t.Fatal(err)
	}
	two.Status = "failed"
	if err := first.FinishCall(ctx, two); !errors.Is(err, model.ErrStateConflict) {
		t.Fatal("cross-attempt write accepted")
	}
}
