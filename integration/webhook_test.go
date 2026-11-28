package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
)

func TestWebhookGitHubLLMPostgresRoundtrip(t *testing.T) {
	db, options := isolatedDB(t)
	mustMigrate(t, db)
	db.SetMaxOpenConns(1) // GitHub 与 LLM 阻塞期间也能 Ping，证明没有跨网络持有数据库连接。
	repo := repository.NewPostgres(db, 3*time.Second)
	ping := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := repo.Ping(ctx); err != nil {
			t.Error("connection held across upstream call", err)
		}
	}
	gitAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ping(); fixture.GitHubHandler().ServeHTTP(w, r) }))
	defer gitAPI.Close()
	gitClient, _ := github.NewClient(gitAPI.URL, "", time.Second)
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ping()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if !bytes.Contains(raw, []byte("added_lines")) || !bytes.Contains(raw, []byte("divide.go")) {
			t.Error("Diff mapping missing from model request")
		}
		// 该文本由本机测试返回，不是真实 AI；却完整走供应商外层协议与内层报告校验。
		report := `{"summary":"local diff check","issues":[{"file":"divide.go","line":4,"severity":"high","message":"division by zero","suggestion":"check b"}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "fake-only", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": report}}}, "usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30}})
	}))
	defer llm.Close()
	engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: llm.URL, APIKey: "fake-only", Model: "fake-only", Timeout: time.Second, MaxOutputTokens: 500, TokenLimitField: "max_completion_tokens", ResponseFormat: "json_object"})
	if err != nil {
		t.Fatal(err)
	}
	svc := service.NewWithChanges(repo, engine, time.Second, gitClient)
	const secret = "integration-test-secret"
	router := handler.NewWebhookRouter(svc, log.New(io.Discard, "", 0), secret, []string{"acme/demo"}, 5*time.Second)
	raw, err := os.ReadFile("../examples/pull-request.json")
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	req := httptest.NewRequest("POST", "/webhook/github", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "db-delivery")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("webhook %d: %s", w.Code, w.Body.String())
	}
	id := strings.TrimPrefix(w.Header().Get("Location"), "/reviews/")
	before, err := svc.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if before.Source.PRNumber != 7 || before.Changes.MergeBaseSHA != fixture.BaseSHA || before.Changes.Skipped[0].Path != "logo.png" || before.Result.Issues[0].File != "divide.go" || before.Result.Issues[0].Line != 4 || before.Result.Metadata.Usage.TotalTokens != 30 {
		t.Fatalf("incomplete persisted data: %+v", before)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := database.Open(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after, err := repository.NewPostgres(reopened, time.Second).GetByID(t.Context(), id)
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatalf("new connection changed snapshot: %v", err)
	}
	t.Log("验签 → 固定 SHA GitHub API → Diff 行号 → 兼容模型协议 → 真实 PostgreSQL → 新连接完整查询通过；仅使用本机假外部服务")
}

func TestSourceCanBeProcessedByNewService(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	repo := repository.NewPostgres(db, time.Second)
	// 只 Submit，模拟未来 API 把 ID 发到 MQ；再新建 Service 按数据库内容 Process。
	source := model.GitHubSource{DeliveryID: "future-worker", Event: "push", Repo: "acme/demo", Ref: "refs/heads/main", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA}
	task, err := service.New(repo, reviewer.NewDemo(), time.Second).Submit(t.Context(), model.ReviewInput{Source: &source})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(fixture.GitHubHandler())
	defer api.Close()
	client, _ := github.NewClient(api.URL, "", time.Second)
	worker := service.NewWithChanges(repo, reviewer.NewDemo(), time.Second, client)
	result, err := worker.Process(t.Context(), task.ID)
	if err != nil || result.Status != model.StatusCompleted || result.Source.DeliveryID != "future-worker" {
		t.Fatalf("persisted source not reusable: %+v %v", result, err)
	}
}
