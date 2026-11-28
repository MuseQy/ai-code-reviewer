package handler_test

import (
	"bytes"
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
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

func TestWebhookFullFlowAndFailureBoundaries(t *testing.T) {
	// 本地假 HTTP 上游 + 真正 GitHub 客户端；只把数据库换成单元测试替身。
	var calls atomic.Int32
	var reject atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if reject.Load() {
			w.WriteHeader(429)
			return
		}
		fixture.GitHubHandler().ServeHTTP(w, r)
	}))
	defer upstream.Close()
	client, _ := github.NewClient(upstream.URL, "", time.Second)
	repo := testutil.NewRepository()
	svc := service.NewWithChanges(repo, reviewer.NewDemo(), time.Second, client)
	const secret = "unit-test-secret-only"
	router := handler.NewWebhookRouter(svc, log.New(io.Discard, "", 0), secret, []string{"acme/demo"}, 2*time.Second)
	raw, err := os.ReadFile("../../examples/push.json")
	if err != nil {
		t.Fatal(err)
	}
	send := func(body []byte, signature string, event string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/webhook/github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", "same-delivery")
		req.Header.Set("X-Hub-Signature-256", signature)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if w := send(raw, "", "push"); w.Code != 401 {
		t.Fatalf("missing signature: %d", w.Code)
	}
	if w := send(append(append([]byte{}, raw...), ' '), signature, "push"); w.Code != 401 {
		t.Fatalf("tamper: %d", w.Code)
	}
	if calls.Load() != 0 {
		t.Fatal("unauthenticated request reached GitHub")
	}
	if w := send([]byte(strings.Repeat("x", 1024*1024+1)), signature, "push"); w.Code != 413 {
		t.Fatalf("body limit: %d", w.Code)
	}
	created := send(raw, signature, "push")
	if created.Code != 200 {
		t.Fatalf("create status=%d body=%s", created.Code, created.Body.String())
	}
	var receipt struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	task, err := svc.GetByID(t.Context(), receipt.TaskID)
	if err != nil || task.Source == nil || task.Changes == nil || task.Result == nil || task.Status != model.StatusCompleted || task.Result.Issues[0].File != "divide.go" || task.Result.Issues[0].Line != 4 {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	// 未注入幂等服务时同一 delivery 会创建独立任务；入站幂等由 service.Idempotent 单独保证。
	second := send(raw, signature, "push")
	var secondReceipt struct {
		TaskID string `json:"task_id"`
	}
	json.Unmarshal(second.Body.Bytes(), &secondReceipt)
	if second.Code != 200 || secondReceipt.TaskID == receipt.TaskID || calls.Load() != 2 {
		t.Fatal("documented non-idempotent behavior changed")
	}
	reject.Store(true)
	failed := send(raw, signature, "push")
	if failed.Code != 503 || failed.Header().Get("Location") == "" {
		t.Fatalf("failure=%d %s", failed.Code, failed.Body.String())
	}
	failedTask, err := svc.GetByID(t.Context(), strings.TrimPrefix(failed.Header().Get("Location"), "/reviews/"))
	if err != nil || failedTask.Status != model.StatusFailed || failedTask.Error.Code != "github_busy" || failedTask.Changes != nil {
		t.Fatalf("failed source task=%+v err=%v", failedTask, err)
	}
	// 专用 Webhook 监听器不能泄露旧审查源码，即使知道 ID 也没有该路由。
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/reviews/"+receipt.TaskID, nil))
	if w.Code != 404 {
		t.Fatal("public router exposes review query")
	}
}
