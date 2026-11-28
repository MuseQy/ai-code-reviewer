package reviewer_test // 从公共接口测试真实适配器，不接触实现内部状态。

import (
	"context"           // 制造取消信号。
	"encoding/json"     // 构造/检查网络 JSON。
	"errors"            // 匹配错误类别。
	"io"                // 读请求体，避免连接上残留未读数据。
	"net/http"          // 假供应商的 HTTP 行为。
	"net/http/httptest" // 启动操作系统分配端口的本机服务器。
	"strings"           // 构造超大输入以及检查敏感信息。
	"sync/atomic"       // 统计调用次数，避免测试 goroutine 之间的数据竞争。
	"testing"           // Go 测试入口。
	"time"              // 控制短超时，测试不会真实等待 45 秒。

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
)

// validReport 是模型应该返回的内层 JSON；外层 response 另行构造。
const validReport = `{"summary":"存在除零风险","issues":[{"severity":"high","line":2,"message":"b 为 0 时会 panic","suggestion":"检查 b 并返回 error"}]}`

// options 为本机测试提供独立的假 Key 和假模型，不读取开发者环境或真实账号。
func options(baseURL string) reviewer.Options {
	return reviewer.Options{
		BaseURL: baseURL, APIKey: "test-key-never-real", Model: "test-model",
		Timeout: time.Second, MaxOutputTokens: 2048,
		TokenLimitField: "max_completion_tokens", ResponseFormat: "json_object",
	}
}

// completion 通过编码器构造两层 JSON，避免手动多重转义。
func completion(content, finishReason string) string {
	value := map[string]any{
		"model": "test-model-actual",
		"choices": []any{map[string]any{
			"finish_reason": finishReason,
			"message":       map[string]any{"content": content},
		}},
		"usage": map[string]int{"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42},
	}
	encoded, _ := json.Marshal(value) // 上面全部是已知可编码的测试数据。
	return string(encoded)
}

// TestCompatibleRequestAndResult 检查真正发送的协议和最终业务结果，而非只测一个内部函数。
func TestCompatibleRequestAndResult(t *testing.T) {
	var calls atomic.Int32 // 假服务器在另一个 goroutine 处理请求。
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key-never-real" {
			t.Error("wrong upstream method, URL, or Authorization") // 不把整个头打印出来。
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing JSON content type")
		}
		var sent struct { // 用独立测试类型检查真正上线的 JSON 字段。
			Model       string `json:"model"`
			Stream      bool   `json:"stream"`
			Limit       int    `json:"max_completion_tokens"`
			LegacyLimit int    `json:"max_tokens"`
			Format      struct {
				Type string `json:"type"`
			} `json:"response_format"`
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		if sent.Model != "test-model" || sent.Stream || sent.Limit != 2048 || sent.LegacyLimit != 0 || sent.Format.Type != "json_object" {
			t.Errorf("wrong request options: %+v", sent)
		}
		if len(sent.Messages) != 2 { // 长度检查失败时及时返回，避免越界掩盖真正的问题。
			t.Error("expected separate system and user messages")
			w.WriteHeader(500)
			return
		}
		if sent.Messages[0].Role != "system" || sent.Messages[1].Role != "user" || !strings.Contains(sent.Messages[0].Content, "JSON") {
			t.Error("missing prompt roles or JSON instruction")
		}
		var user map[string]string
		if err := json.Unmarshal([]byte(sent.Messages[1].Content), &user); err != nil {
			t.Error(err)
		}
		if user["language"] != "go" || user["code_with_line_numbers"] != "1 | func divide(a, b int) int {\n2 |     return a / b\n3 | }\n" {
			t.Errorf("wrong line mapping: %v", user)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completion(validReport, "stop")) // 模拟外层 HTTP 响应，含实际模型名和 Token 数据。
	}))
	defer upstream.Close()                                                // 无论测试成功或失败都释放监听资源。
	engine, err := reviewer.NewCompatible(options(upstream.URL + "/v1/")) // 验证根地址末尾斜杠的处理。
	if err != nil {
		t.Fatal(err)
	}
	input := model.ReviewInput{Language: "go", Code: "func divide(a, b int) int {\n    return a / b\n}"}
	result, err := engine.Review(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Issues) != 1 || result.Issues[0].Line != 2 || result.Metadata.Provider != "openai-compatible" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Metadata.Model != "test-model-actual" || result.Metadata.PromptVersion != reviewer.PromptVersion || result.Metadata.Usage == nil || result.Metadata.Usage.TotalTokens != 42 {
		t.Fatalf("missing execution metadata: %+v", result.Metadata)
	}
	if calls.Load() != 1 {
		t.Fatalf("wanted one paid-call boundary, got %d", calls.Load())
	}
}

// TestCompatibleRejectsBadUpstream 验证 HTTP 失败、生成中断、非法报告不会被当作审查成功。
func TestCompatibleRejectsBadUpstream(t *testing.T) {
	for _, tc := range []struct {
		name   string // 场景名。
		status int    // 上游 HTTP 状态码。
		body   string // 上游原始响应体。
		want   error  // 本地稳定错误类别。
	}{
		{"unauthorized", 401, "private-secret-code", model.ErrUpstream},
		{"server_error", 500, "private-secret-code", model.ErrUpstream},
		{"limited", 429, "private-secret-code", model.ErrUpstreamBusy},
		{"invalid_envelope", 200, "private-secret-code", model.ErrInvalidResult},
		{"empty_choices", 200, `{"choices":[]}`, model.ErrInvalidResult},
		{"truncated_even_if_json_valid", 200, completion(validReport, "length"), model.ErrInvalidResult},
		{"refusal", 200, `{"choices":[{"finish_reason":"stop","message":{"refusal":"private-secret-code"}}]}`, model.ErrInvalidResult},
		{"markdown", 200, completion("```json\n"+validReport+"\n```", "stop"), model.ErrInvalidResult},
		{"two_reports", 200, completion(validReport+validReport, "stop"), model.ErrInvalidResult},
		{"missing_issues", 200, completion(`{"summary":"ok"}`, "stop"), model.ErrInvalidResult},
		{"null_issues", 200, completion(`{"summary":"ok","issues":null}`, "stop"), model.ErrInvalidResult},
		{"null_summary", 200, completion(`{"summary":null,"issues":[]}`, "stop"), model.ErrInvalidResult},
		{"null_document", 200, completion("null", "stop"), model.ErrInvalidResult},
		{"unknown_field", 200, completion(`{"summary":"ok","issues":[],"metadata":{}}`, "stop"), model.ErrInvalidResult},
		{"bad_severity", 200, completion(strings.Replace(validReport, "high", "critical", 1), "stop"), model.ErrInvalidResult},
		{"line_zero", 200, completion(strings.Replace(validReport, `"line":2`, `"line":0`, 1), "stop"), model.ErrInvalidResult},
		{"line_overflow", 200, completion(strings.Replace(validReport, `"line":2`, `"line":4`, 1), "stop"), model.ErrInvalidResult},
		{"missing_suggestion", 200, completion(`{"summary":"ok","issues":[{"severity":"low","line":1,"message":"m"}]}`, "stop"), model.ErrInvalidResult},
		{"huge_envelope", 200, strings.Repeat(" ", 1024*1024+1), model.ErrInvalidResult},
		{"negative_usage", 200, strings.Replace(completion(validReport, "stop"), `"total_tokens":42`, `"total_tokens":-1`, 1), model.ErrInvalidResult},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			engine, err := reviewer.NewCompatible(options(upstream.URL))
			if err != nil {
				t.Fatal(err)
			}
			_, err = engine.Review(context.Background(), model.ReviewInput{Code: "a\nb\nc"})
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-secret-code") {
				t.Fatalf("error=%v want=%v", err, tc.want)
			}
			if calls.Load() != 1 {
				t.Fatal("adapter must not retry automatically")
			}
		})
	}
}

// TestCompatibilityOptionsAndUnknownUsage 验证 legacy 字段、无 response_format、未知用量与空问题列表。
func TestCompatibilityOptionsAndUnknownUsage(t *testing.T) {
	for _, usage := range []string{"null", `{"prompt_tokens":1}`} { // null 和部分缺失都应视为未知。
		t.Run(usage, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var sent map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Error(err)
				}
				if string(sent["max_tokens"]) != "2048" || sent["max_completion_tokens"] != nil || sent["response_format"] != nil {
					t.Error("legacy/prompt options not respected")
				}
				_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"summary\":\"未发现明确问题\",\"issues\":[]}"}}],"usage":`+usage+`}`)
			}))
			defer upstream.Close()
			cfg := options(upstream.URL)
			cfg.TokenLimitField, cfg.ResponseFormat = "max_tokens", "prompt"
			engine, err := reviewer.NewCompatible(cfg)
			if err != nil {
				t.Fatal(err)
			}
			result, err := engine.Review(context.Background(), model.ReviewInput{Code: "x"})
			if err != nil {
				t.Fatal(err)
			}
			if result.Issues == nil || len(result.Issues) != 0 || result.Metadata.Usage != nil || result.Metadata.Model != "test-model" {
				t.Fatalf("unexpected missing-field semantics: %+v", result)
			}
		})
	}
}

// TestNetworkCancellation 检查真实 HTTP I/O 被中断，分别覆盖父 context 和 Client.Timeout（含读 Body 阶段）。
func TestNetworkCancellation(t *testing.T) {
	for _, scenario := range []string{"parent_cancel", "client_before_headers", "client_during_body"} {
		t.Run(scenario, func(t *testing.T) {
			entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body) // 先读完请求，观察的就是等待模型响应阶段。
				if scenario == "client_during_body" {
					w.WriteHeader(200)
					w.(http.Flusher).Flush() // 先发送头，再停在响应体，测试两种超时发生位置。
				}
				close(entered) // 通知测试客户端已到达上游。
				select {
				case <-r.Context().Done():
					close(canceled) // 客户端取消连接应传播到假服务器。
				case <-release: // 测试失败时也能退出，避免 Close 一直等待。
				}
			}))
			defer upstream.Close()
			defer close(release) // 后注册的 defer 先执行，因此先释放 Handler 再关闭服务器。
			cfg := options(upstream.URL)
			cfg.Timeout = 250 * time.Millisecond
			if scenario == "parent_cancel" {
				cfg.Timeout = 3 * time.Second
			}
			engine, err := reviewer.NewCompatible(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			outcome := make(chan error, 1)
			go func() {
				_, err := engine.Review(ctx, model.ReviewInput{Code: "x"})
				outcome <- err // 缓冲通道避免测试提前结束后此 goroutine 卡住。
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream was never reached")
			}
			want := context.DeadlineExceeded
			if scenario == "parent_cancel" {
				cancel()
				want = context.Canceled
			}
			select {
			case err := <-outcome:
				if !errors.Is(err, want) {
					t.Fatalf("error=%v want=%v", err, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("outbound HTTP did not stop")
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("cancellation did not reach upstream")
			}
		})
	}
}

// TestRedirectIsNotFollowed 确保响应的 Location 不会把提交代码或 Key 转发到另一个端点。
func TestRedirectIsNotFollowed(t *testing.T) {
	var reached atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, 307) }))
	defer source.Close()
	engine, err := reviewer.NewCompatible(options(source.URL))
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.Review(context.Background(), model.ReviewInput{Code: "x"})
	if !errors.Is(err, model.ErrUpstream) || reached.Load() {
		t.Fatalf("redirect followed=%v error=%v", reached.Load(), err)
	}
}

// TestOptionsValidation 验证真实模式配置错误会尽早失败，不产生网络访问。
func TestOptionsValidation(t *testing.T) {
	cases := []struct {
		name   string
		change func(*reviewer.Options)
	}{
		{"missing_key", func(o *reviewer.Options) { o.APIKey = "" }},
		{"missing_model", func(o *reviewer.Options) { o.Model = "" }},
		{"relative_url", func(o *reviewer.Options) { o.BaseURL = "/v1" }},
		{"insecure_remote", func(o *reviewer.Options) { o.BaseURL = "http://example.com/v1" }},
		{"url_credentials", func(o *reviewer.Options) { o.BaseURL = "https://name:secret@example.com/v1" }},
		{"url_query", func(o *reviewer.Options) { o.BaseURL = "https://example.com/v1?key=secret" }},
		{"full_endpoint", func(o *reviewer.Options) { o.BaseURL = "https://example.com/v1/chat/completions" }},
		{"zero_timeout", func(o *reviewer.Options) { o.Timeout = 0 }},
		{"zero_tokens", func(o *reviewer.Options) { o.MaxOutputTokens = 0 }},
		{"bad_field", func(o *reviewer.Options) { o.TokenLimitField = "wrong" }},
		{"bad_format", func(o *reviewer.Options) { o.ResponseFormat = "wrong" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := options("https://example.com/v1")
			tc.change(&cfg)
			if _, err := reviewer.NewCompatible(cfg); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestCompatibleRetriesTransient429And503AndSendsTemperature(t *testing.T) {
	var calls atomic.Int32
	var seenTemp *float64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent struct {
			Temperature *float64 `json:"temperature"`
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		seenTemp = sent.Temperature
		n := calls.Add(1)
		switch n {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "temporary unavailable")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, completion(validReport, "stop"))
		}
	}))
	defer upstream.Close()

	zero := 0.0
	cfg := options(upstream.URL)
	cfg.Temperature = &zero
	cfg.MaxRetries = 2
	cfg.RetryBaseDelay = 5 * time.Millisecond
	engine, err := reviewer.NewCompatible(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res, err := engine.Review(context.Background(), model.ReviewInput{Language: "go", Code: "a\nb\nc"})
	if err != nil {
		t.Fatalf("expected recovery after retries, got %v", err)
	}
	if calls.Load() != 3 || len(res.Issues) != 1 || seenTemp == nil || *seenTemp != 0 {
		t.Fatalf("calls=%d issues=%d temp=%v", calls.Load(), len(res.Issues), seenTemp)
	}
}

func TestCompatibleDoesNotRetry401EvenWhenRetriesEnabled(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "bad key")
	}))
	defer upstream.Close()

	cfg := options(upstream.URL)
	cfg.MaxRetries = 3
	cfg.RetryBaseDelay = 5 * time.Millisecond
	engine, err := reviewer.NewCompatible(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Review(context.Background(), model.ReviewInput{Code: "x"}); !errors.Is(err, model.ErrUpstream) {
		t.Fatalf("expected ErrUpstream, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("401 must not retry, got %d calls", calls.Load())
	}
}
