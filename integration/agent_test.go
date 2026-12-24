package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/idempotency"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/tokenreview"
	"ai-code-reviewer/internal/worker"
)

// 只有 GitHub 和模型使用本地 HTTP 替身。真实验签、投递、Worker、历史查询和账本持久化。
func TestPRAgentWebhookToReviewComment(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	redisClient, redisPrefix := redisFixture(t)
	raw, prefix, _ := brokerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 3*time.Second)
	logger := log.New(io.Discard, "", 0)
	svc := service.NewIdempotent(repo, idempotency.NewRedisGate(redisClient, redisPrefix, 15*time.Second, time.Second), logger)

	// 同一 PR 的旧报告，以及三条更近但不符合条件的记录。
	old := strings.Repeat("a", 40)
	for i, row := range []struct {
		repo          string
		pr            int
		head, summary string
	}{
		{"acme/demo", 7, old, "prior evidence"}, {"other/demo", 7, old, "unrelated repo"},
		{"acme/demo", 8, old, "unrelated PR"}, {"acme/demo", 7, fixture.HeadSHA, "same head"},
	} {
		source := model.GitHubSource{Event: "pull_request", Action: "opened", PRNumber: row.pr, Repo: row.repo, HeadSHA: row.head, BaseSHA: fixture.BaseSHA, Ref: "feature", DeliveryID: fmt.Sprintf("prior-%d", i)}
		data, _ := json.Marshal(source)
		if _, err := db.ExecContext(ctx, `WITH seed AS (
            INSERT INTO review_tasks(id,language,code,status,github_source)
            VALUES($1,'go','','completed',$2::jsonb) RETURNING id)
            INSERT INTO review_results(task_id,summary,provider,model,prompt_version,latency_ms)
            SELECT id,$3,'test','test','test',1 FROM seed`, source.DeliveryID, string(data), row.summary); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "local-agent-fixture-secret"
	router := handler.NewWebhookRouter(svc, logger, secret, []string{"acme/demo"}, 5*time.Second)
	body, err := os.ReadFile("../examples/pull-request.json")
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req := httptest.NewRequest("POST", "/webhook/github", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "agent-example")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	accepted := httptest.NewRecorder()
	router.ServeHTTP(accepted, req)
	if accepted.Code != 202 {
		t.Fatal(accepted.Code, accepted.Body.String())
	}
	id := strings.TrimPrefix(accepted.Header().Get("Location"), "/reviews/")
	publisher, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	if sent, err := repo.DispatchOne(ctx, publisher.Publish); err != nil || !sent {
		t.Fatal(sent, err)
	}
	consumer, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	deliveries, err := consumer.Consume(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var posts, rounds atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("/", fixture.GitHubHandler())
	mux.HandleFunc("POST /repos/acme/demo/pulls/7/reviews", func(w http.ResponseWriter, r *http.Request) {
		var review struct {
			Commit   string `json:"commit_id"`
			Comments []struct {
				Path, Side string
				Line       int
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.Commit != fixture.HeadSHA || len(review.Comments) != 1 ||
			review.Comments[0].Path != "divide.go" || review.Comments[0].Line != 4 || review.Comments[0].Side != "RIGHT" {
			t.Error(review, err)
		}
		posts.Add(1)
		w.WriteHeader(201)
	})
	gh := httptest.NewServer(mux)
	defer gh.Close()
	client, err := github.NewClient(gh.URL, "", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var chat struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&chat); err != nil {
			t.Error(err)
			return
		}
		if rounds.Add(1) == 1 {
			fmt.Fprint(w, `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[
                {"id":"hist","type":"function","function":{"name":"get_review_history","arguments":"{}"}},
                {"id":"ref","type":"function","function":{"name":"find_references","arguments":"{\"symbol\":\"divide\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		m := chat.Messages
		if len(m) != 5 || !strings.Contains(m[3].Content, "prior evidence") || !strings.Contains(m[4].Content, "Average") {
			t.Error("wrong evidence", m)
		}
		report := `{"summary":"local fixture","issues":[{"file":"divide.go","line":4,"severity":"high","message":"zero denominator","suggestion":"validate b"}]}`
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}],"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}}`, report)
	}))
	defer llm.Close()
	engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: llm.URL, APIKey: "local", Model: "fixture", Timeout: 3 * time.Second, MaxOutputTokens: 512, TokenLimitField: "max_tokens", ResponseFormat: "json_object"})
	if err != nil {
		t.Fatal(err)
	}
	runner := &tokenreview.Runner{Next: engine, FinalizeTimeout: 3 * time.Second, ContextSource: client,
		Agent:   agent.Options{Enabled: true, MaxRounds: 3, MaxTools: 3, MaxTokens: 30000},
		Planner: tokenreview.Planner{Options: tokenreview.Options{ContextWindow: 16384, MaxOutput: 512, SafetyMargin: 128, MaxTotalPrompt: 30000, MaxChunks: 4, Filter: true}, Estimate: reviewer.EstimateTokens, EstimatorName: "char-class-v2"}}
	w := worker.Worker{Repo: repo, Reviewer: runner, Changes: client, Commenter: client, TaskTimeout: 12 * time.Second, Lease: 30 * time.Second, FinalizeTimeout: 3 * time.Second, Logger: logger}
	if err := w.Handle(ctx, nextDelivery(t, ctx, deliveries)); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetByID(ctx, id)
	if err != nil || saved.Status != model.StatusCompleted || len(saved.Calls) != 1 || posts.Load() != 1 || rounds.Load() != 2 {
		t.Fatal(err, saved, posts.Load(), rounds.Load())
	}
	meta := saved.Result.Metadata
	if meta.Usage.TotalTokens != 55 || meta.Optimization.Agent.ToolCalls != 2 || len(saved.Calls[0].Metadata.Agent.Rounds) != 2 {
		t.Fatal(meta)
	}
	stored, _ := json.Marshal(saved)
	if bytes.Contains(stored, []byte("prior evidence")) || bytes.Contains(stored, []byte("Average")) {
		t.Fatal("raw tool data was persisted")
	}
	t.Log("PR #7 · Webhook 202 → Outbox → RabbitMQ → Worker → 2 个工具 → PostgreSQL → 本机模拟 GitHub 收到 divide.go:4 行评")
}

func TestPRWritebackRecoveryDedupAndStaleHead(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	repo := repository.NewPostgres(db, 3*time.Second).WithPRWriteback(true)
	pr := model.GitHubSource{
		DeliveryID: "wb-delivery-1", Event: "pull_request", Action: "opened",
		Repo: "acme/demo", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA, Ref: "feature", PRNumber: 7,
	}
	task := model.Review{ID: "task-wb-recover", Language: "diff", Repo: pr.Repo, CommitID: pr.HeadSHA, Source: &pr}
	if err := repo.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := repo.Start(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	report := model.ReviewResult{
		Summary:  "found bug",
		Issues:   []model.Issue{{File: "divide.go", Severity: "high", Line: 4, Message: "div zero", Suggestion: "check b"}},
		Metadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "fixture", PromptVersion: reviewer.AgentPromptVersion},
	}
	if err := repo.Complete(ctx, task.ID, report); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetByID(ctx, task.ID)
	if err != nil || saved.WritebackStatus != "pending" {
		t.Fatalf("expected pending writeback after Complete, got %+v err=%v", saved, err)
	}

	var attempts atomic.Int32
	var posted atomic.Int32
	currentHead := fixture.HeadSHA
	var reviewBody string
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/acme/demo/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": currentHead}})
		case "GET /repos/acme/demo/pulls/7/reviews":
			if reviewBody != "" {
				_ = json.NewEncoder(w).Encode([]map[string]string{{"body": reviewBody}})
				return
			}
			_, _ = w.Write([]byte("[]"))
		case "GET /repos/acme/demo/issues/7/comments":
			_, _ = w.Write([]byte("[]"))
		case "POST /repos/acme/demo/pulls/7/reviews":
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable) // 首次模拟 GitHub 503
				return
			}
			var req struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			reviewBody = req.Body
			posted.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	client, err := github.NewClient(gh.URL, "", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	postFn := func(c context.Context, t model.Review) error {
		return client.PostPRReviewForTask(c, t.ID, *t.Source, *t.Result)
	}

	// 1. 首次回写遇 503，状态应留在 pending 并记录错误，且不重调模型。
	if ran, err := repo.DeliverWriteback(ctx, task.ID, 10*time.Second, postFn); err != nil || !ran {
		t.Fatalf("first deliver: ran=%v err=%v", ran, err)
	}
	after1, _ := repo.GetByID(ctx, task.ID)
	if after1.WritebackStatus != "pending" || after1.WritebackAttempts != 1 || after1.WritebackError != "github_error" {
		t.Fatalf("unexpected state after 503: %+v", after1)
	}

	// 2. 跳过退避窗口，由 Relay 通用补发（taskID=""）成功送达并标记 posted。
	if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET writeback_next_at = clock_timestamp() WHERE id = $1`, task.ID); err != nil {
		t.Fatal(err)
	}
	if ran, err := repo.DeliverWriteback(ctx, "", 10*time.Second, postFn); err != nil || !ran {
		t.Fatalf("retry deliver: ran=%v err=%v", ran, err)
	}
	after2, _ := repo.GetByID(ctx, task.ID)
	if after2.WritebackStatus != "posted" || after2.WritebackAttempts != 2 || posted.Load() != 1 {
		t.Fatalf("unexpected state after retry: %+v posted=%d", after2, posted.Load())
	}
	// 验证回写重试与完成不会修改 review_tasks.updated_at，避免干扰同 PR 新提交的 PreviousReview 历史查询。
	if !after2.UpdatedAt.Equal(saved.UpdatedAt) {
		t.Fatalf("writeback mutated updated_at: before=%s after=%s", saved.UpdatedAt, after2.UpdatedAt)
	}
	nextPR := pr
	nextPR.DeliveryID = "wb-delivery-next"
	nextPR.HeadSHA = strings.Repeat("d", 40)
	nextTask := model.Review{ID: "task-wb-next-commit", Language: "diff", Repo: nextPR.Repo, CommitID: nextPR.HeadSHA, Source: &nextPR}
	if err := repo.CreateTask(ctx, nextTask); err != nil {
		t.Fatal(err)
	}
	claimedNext, err := repo.Claim(ctx, nextTask.ID, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	prev, err := claimedNext.PreviousReview(ctx, nextTask.ID)
	if err != nil || prev == nil || prev.HeadSHA != fixture.HeadSHA || prev.Summary != "found bug" {
		t.Fatalf("expected prior review visible after writeback: prev=%+v err=%v", prev, err)
	}

	// 3. 另一条旧提交任务在 PR 已更新到新 head 时自动标为 stale 并跳过发评。
	taskStale := model.Review{ID: "task-wb-stale", Language: "diff", Repo: pr.Repo, CommitID: pr.HeadSHA, Source: &pr}
	if err := repo.CreateTask(ctx, taskStale); err != nil {
		t.Fatal(err)
	}
	_ = repo.Start(ctx, taskStale.ID)
	_ = repo.Complete(ctx, taskStale.ID, report)
	currentHead = strings.Repeat("b", 40)
	if ran, err := repo.DeliverWriteback(ctx, taskStale.ID, 10*time.Second, postFn); err != nil || !ran {
		t.Fatalf("stale deliver: ran=%v err=%v", ran, err)
	}
	afterStale, _ := repo.GetByID(ctx, taskStale.ID)
	if afterStale.WritebackStatus != "stale" || afterStale.WritebackError != "pr_head_stale" || posted.Load() != 1 {
		t.Fatalf("expected stale skip, got %+v posted=%d", afterStale, posted.Load())
	}
}
