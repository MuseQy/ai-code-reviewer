package handler_test // 贯穿两次真实 HTTP 通信，但供应商由本机测试服务器扮演。

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

// TestLLMHTTPPipeline 是无需 Key 的完整真实适配器验收；不是实际模型质量评估。
func TestLLMHTTPPipeline(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"local-test-model","choices":[{"finish_reason":"stop","message":{"content":"{\"summary\":\"除零风险\",\"issues\":[{\"severity\":\"high\",\"line\":2,\"message\":\"除数为零时 panic\",\"suggestion\":\"先校验除数\"}]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)
	}))
	defer upstream.Close()
	engine, err := reviewer.NewCompatible(reviewer.Options{
		BaseURL: upstream.URL, APIKey: "local-fake-key", Model: "local-test-model", Timeout: time.Second,
		MaxOutputTokens: 2048, TokenLimitField: "max_completion_tokens", ResponseFormat: "json_object",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(testutil.NewRepository(), engine, time.Second) // 和 main 相同的组装方式，仅替换配置地址。
	app := httptest.NewServer(handler.NewRouter(svc, metricsStub{}, log.New(io.Discard, "", 0), 2*time.Second))
	defer app.Close()
	created, err := app.Client().Post(app.URL+"/reviews", "application/json", strings.NewReader(`{"language":" Go ","code":"func divide(a, b int) int {\n    return a / b\n}"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer created.Body.Close()
	raw, err := io.ReadAll(created.Body)
	if err != nil {
		t.Fatal(err)
	}
	if created.StatusCode != 201 {
		t.Fatalf("status=%d body=%s", created.StatusCode, raw)
	}
	var review model.Review
	if err := json.Unmarshal(raw, &review); err != nil {
		t.Fatal(err)
	}
	if review.Language != "go" || len(review.Result.Issues) != 1 || review.Result.Metadata.Provider != "openai-compatible" || review.Result.Metadata.Usage == nil || review.Result.Metadata.Usage.TotalTokens != 30 {
		t.Fatalf("wrong pipeline result: %+v", review)
	}
	fetched, err := app.Client().Get(app.URL + created.Header.Get("Location")) // 跟随业务 Location 查询相同记录。
	if err != nil {
		t.Fatal(err)
	}
	defer fetched.Body.Close()
	saved, err := io.ReadAll(fetched.Body)
	if err != nil {
		t.Fatal(err)
	}
	if fetched.StatusCode != 200 || string(saved) != string(raw) || calls.Load() != 1 {
		t.Fatalf("query changed the record or called LLM again: calls=%d status=%d", calls.Load(), fetched.StatusCode)
	}
	t.Log("POST /reviews → Service → 本机假 LLM HTTP → 双层 JSON 解析 → 测试替身保存 → GET 查询：通过；无真实 API 消耗")
}
