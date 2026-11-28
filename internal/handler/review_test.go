// 外部测试包只通过导出的 NewRouter 测试行为，不依赖 Handler 的内部实现。
package handler_test

import (
	"context"           // 验证中间件的时间预算和取消传播。
	"encoding/json"     // 生成请求、读取响应。
	"errors"            // 构造依赖故障。
	"io"                // io.Discard 丢弃测试日志，io.ReadAll 读取响应体。
	"log"               // 创建供 Router 使用的日志对象。
	"net/http"          // HTTP 方法、状态码、真实客户端。
	"net/http/httptest" // 标准库的测试请求、响应记录器和临时服务器。
	"strings"           // 把字符串作为请求体读取，以及构造边界数据。
	"testing"           // Go 测试框架；以 Test 开头的函数会被 go test 发现。
	"time"              // 检查下游收到的截止时间。

	"ai-code-reviewer/internal/handler"  // 被测 HTTP 层。
	"ai-code-reviewer/internal/model"    // 解码成功响应。
	"ai-code-reviewer/internal/reviewer" // 使用真实模拟审查器。
	"ai-code-reviewer/internal/service"  // 组装业务层。
	"ai-code-reviewer/internal/testutil" // 用内存替身验证 HTTP 行为；真实数据库另测。
)

// newRouter 每次创建独立仓库，测试之间不会互相污染数据。
func newRouter() http.Handler {
	svc := service.New(testutil.NewRepository(), reviewer.NewDemo(), time.Second)           // 与 main 的组装方式相同。
	return handler.NewRouter(svc, metricsStub{}, log.New(io.Discard, "", 0), 5*time.Second) // 测试中不需要显示访问日志。
}

// send 不占用真实端口，直接通过 ServeHTTP 驱动完整的中间件和路由链路。
func send(router http.Handler, method, path, body, contentType string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body)) // 构造可供服务端处理的请求。
	if contentType != "" {                                          // 允许测试 Content-Type 缺失的情况。
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder() // 记录状态码、响应头和响应体，方便后续断言。
	router.ServeHTTP(w, r)      // 同步执行一次完整请求。
	return w
}

// TestCreateThenGet 验证提交 → 保存 → 查询的数据一致性，而不只是“接口返回了 200”。
func TestCreateThenGet(t *testing.T) {
	router := newRouter()                                                             // 此测试中的 POST 和 GET 共享同一个仓库。
	code := "\tfunc add(a, b int) int {\n\treturn a + b // 中文注释\n}\n"                 // 包含缩进、换行和中文。
	payload, err := json.Marshal(map[string]string{"code": code, "language": " Go "}) // 自动处理 JSON 转义。
	if err != nil {
		t.Fatal(err) // Fatal 报告失败并停止本测试。
	}
	created := send(router, http.MethodPost, "/reviews", string(payload), "application/json; charset=utf-8")
	if created.Code != http.StatusCreated { // 创建资源应返回 201。
		t.Fatalf("create status=%d body=%s", created.Code, created.Body.String())
	}
	var review model.Review // 准备接收响应结构体。
	if err := json.Unmarshal(created.Body.Bytes(), &review); err != nil {
		t.Fatal(err)
	}
	if review.Code != code || review.Language != "go" || review.Status != model.StatusCompleted {
		t.Fatalf("unexpected record: %+v", review) // %+v 输出结构体字段名和值，便于定位差异。
	}
	if !strings.HasPrefix(review.ID, "review-") || len(review.ID) != 39 || review.CreatedAt.IsZero() {
		t.Fatalf("missing server-generated metadata: %+v", review)
	}
	if !strings.Contains(review.Result.Summary, "未调用 AI") { // 模拟结果必须明确，不制造“真实 AI 已审查”的误解。
		t.Fatalf("misleading summary: %s", review.Result.Summary)
	}
	location := created.Header().Get("Location") // 从创建响应中拿查询地址，不硬编码随机 ID。
	if location != "/reviews/"+review.ID {
		t.Fatalf("unexpected Location: %s", location)
	}
	fetched := send(router, http.MethodGet, location, "", "") // 查询刚创建的记录。
	if fetched.Code != http.StatusOK || fetched.Body.String() != created.Body.String() {
		t.Fatalf("stored result differs: status=%d body=%s", fetched.Code, fetched.Body.String())
	}
	second := send(router, http.MethodPost, "/reviews", string(payload), "application/json") // 相同输入再次提交。
	if second.Code != http.StatusCreated || second.Header().Get("Location") == location {
		t.Fatal("each manual POST should create a separate review") // 手动提交入口不做幂等去重。
	}
	fresh := send(newRouter(), http.MethodGet, location, "", "") // 新仓库模拟服务重启。
	if fresh.Code != http.StatusNotFound {
		t.Fatalf("a fresh repository should be empty, got %d", fresh.Code)
	}
}

// TestRequestBoundaries 用表驱动子测试验证输入错误与边界；每一行代表独立场景。
func TestRequestBoundaries(t *testing.T) {
	cases := []struct { // 匿名结构体切片，仅用于组织测试数据。
		name        string // 子测试名，失败时会显示。
		body        string // 原始 JSON 请求体。
		contentType string // 请求头。
		status      int    // 期望 HTTP 状态码。
		errorCode   string // 期望错误分类；成功时为空。
	}{
		{"minimal", `{"code":"x"}`, "application/json", 201, ""},
		{"empty_code", `{"code":" \n\t"}`, "application/json", 400, "invalid_input"},
		{"missing_code", `{}`, "application/json", 400, "invalid_input"},
		{"null_code", `{"code":null}`, "application/json", 400, "invalid_input"},
		{"empty_body", "", "application/json", 400, "invalid_json"},
		{"null_body", "null", "application/json", 400, "invalid_json"},
		{"array", `[]`, "application/json", 400, "invalid_json"},
		{"wrong_type", `{"code":123}`, "application/json", 400, "invalid_json"},
		{"wrong_language_type", `{"code":"x","language":42}`, "application/json", 400, "invalid_json"},
		{"unknown_field", `{"code":"x","coed":"y"}`, "application/json", 400, "invalid_json"},
		{"malformed", `{"code":`, "application/json", 400, "invalid_json"},
		{"two_objects", `{"code":"x"}{"code":"y"}`, "application/json", 400, "invalid_json"},
		{"trailing_null", `{"code":"x"} null`, "application/json", 400, "invalid_json"},
		{"trailing_junk", `{"code":"x"}oops`, "application/json", 400, "invalid_json"},
		{"trailing_space", "{\"code\":\"x\"}\n\t", "application/json", 201, ""},
		{"missing_content_type", `{"code":"x"}`, "", 415, "unsupported_media_type"},
		{"wrong_content_type", `{"code":"x"}`, "text/plain", 415, "unsupported_media_type"},
		{"long_language", `{"code":"x","language":"` + strings.Repeat("a", 33) + `"}`, "application/json", 400, "invalid_input"},
		{"code_at_limit", `{"code":"` + strings.Repeat("a", service.MaxCodeBytes) + `"}`, "application/json", 201, ""},
		{"code_over_limit", `{"code":"` + strings.Repeat("a", service.MaxCodeBytes+1) + `"}`, "application/json", 400, "invalid_input"},
		{"body_over_limit", `{"code":"` + strings.Repeat("a", 1024*1024) + `"}`, "application/json", 413, "body_too_large"},
		{"oversized_trailing_space", `{"code":"x"}` + strings.Repeat(" ", 1024*1024), "application/json", 413, "body_too_large"},
	}
	for _, tc := range cases { // tc 是当前测试场景；没有使用并行子测试，便于逐步阅读。
		t.Run(tc.name, func(t *testing.T) {
			response := send(newRouter(), http.MethodPost, "/reviews", tc.body, tc.contentType)
			if response.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", response.Code, tc.status, response.Body.String())
			}
			if response.Header().Get("Content-Type") != "application/json; charset=utf-8" || !json.Valid(response.Body.Bytes()) {
				t.Fatal("business response must be valid JSON with the correct content type")
			}
			if tc.errorCode != "" && !strings.Contains(response.Body.String(), `"code": "`+tc.errorCode+`"`) {
				t.Fatalf("wrong error category: %s", response.Body.String())
			}
			if tc.status == http.StatusCreated { // 最小请求省略 language，应由业务层默认成 go。
				var review model.Review
				if err := json.Unmarshal(response.Body.Bytes(), &review); err != nil || review.Language != "go" {
					t.Fatalf("unexpected default language: %q error=%v", review.Language, err)
				}
			}
		})
	}
}

// TestRouterAndHealth 验证路由的 404/405，以及健康检查不依赖输入代码。
func TestRouterAndHealth(t *testing.T) {
	router := newRouter()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/health", 200},
		{http.MethodGet, "/reviews/missing", 404},
		{http.MethodGet, "/unknown", 404},
		{http.MethodGet, "/reviews", 200},
		{http.MethodDelete, "/reviews/missing", 405},
	} {
		response := send(router, tc.method, tc.path, "", "")
		if response.Code != tc.status {
			t.Errorf("%s %s: status=%d want=%d", tc.method, tc.path, response.Code, tc.status)
		}
		if tc.status == 405 && response.Header().Get("Allow") == "" { // 方法错误应告诉客户端允许的方法。
			t.Error("405 response is missing Allow header")
		}
	}
	health := send(router, http.MethodGet, "/health", "", "")
	if !strings.Contains(health.Body.String(), `"status": "ok"`) {
		t.Fatalf("unexpected health body: %s", health.Body.String())
	}
}

// TestRealHTTPRoundTrip 使用真实本机 TCP 连接，覆盖仅用 Recorder 无法模拟的网络行为。
func TestRealHTTPRoundTrip(t *testing.T) {
	server := httptest.NewServer(newRouter()) // 操作系统自动分配临时端口，无需占用 8080。
	defer server.Close()                      // 测试结束时关闭监听和连接。
	client := server.Client()                 // 使用测试服务器配套的客户端。
	created, err := client.Post(server.URL+"/reviews", "application/json", strings.NewReader(`{"code":"func add(a, b int) int { return a+b }"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer created.Body.Close() // HTTP 客户端负责关闭响应体，便于复用连接。
	createdBody, err := io.ReadAll(created.Body)
	if err != nil {
		t.Fatal(err)
	}
	if created.StatusCode != 201 {
		t.Fatalf("create: %d %s", created.StatusCode, createdBody)
	}
	fetched, err := client.Get(server.URL + created.Header.Get("Location")) // 使用服务端提供的资源地址。
	if err != nil {
		t.Fatal(err)
	}
	defer fetched.Body.Close()
	fetchedBody, err := io.ReadAll(fetched.Body)
	if err != nil {
		t.Fatal(err)
	}
	if fetched.StatusCode != 200 || string(fetchedBody) != string(createdBody) {
		t.Fatalf("HTTP round trip differs: status=%d body=%s", fetched.StatusCode, fetchedBody)
	}
	head, err := client.Head(server.URL + "/health") // Go 的 GET 路由也匹配 HEAD，但网络响应没有 Body。
	if err != nil {
		t.Fatal(err)
	}
	defer head.Body.Close()
	headBody, err := io.ReadAll(head.Body)
	if err != nil || head.StatusCode != 200 || len(headBody) != 0 {
		t.Fatalf("HEAD: status=%d body=%s error=%v", head.StatusCode, headBody, err)
	}
}

// reviewerFunc 为 HTTP 测试替换审查器，不必接入真正 AI 就能触发错误分支。
type reviewerFunc func(context.Context, model.ReviewInput) (model.ReviewResult, error)

func (f reviewerFunc) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	return f(ctx, input) // 函数类型通过这个方法满足 Reviewer 接口。
}

// TestDependencyErrors 验证业务错误穿过 Service 包装后，HTTP 层仍能正确分类。
func TestDependencyErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"provider_failure", errors.New("private-provider-details"), 500},
		{"upstream_http", model.ErrUpstream, 502},
		{"invalid_model", model.ErrInvalidResult, 502},
		{"upstream_limited", model.ErrUpstreamBusy, 503},
		{"deadline", context.DeadlineExceeded, 504},
		{"canceled", context.Canceled, 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := reviewerFunc(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				return model.ReviewResult{}, tc.err // 主动返回指定错误，只验证映射，不等待真实超时。
			})
			svc := service.New(testutil.NewRepository(), engine, time.Second)
			router := handler.NewRouter(svc, metricsStub{}, log.New(io.Discard, "", 0), 5*time.Second)
			response := send(router, http.MethodPost, "/reviews", `{"code":"x"}`, "application/json")
			if response.Code != tc.status || !json.Valid(response.Body.Bytes()) {
				t.Fatalf("status=%d want=%d body=%s", response.Code, tc.status, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "private-provider-details") {
				t.Fatal("internal provider details leaked to the client")
			}
		})
	}
}

// TestMiddlewareContext 检查 ctx 确实到达下游，并在请求结束时释放资源。
func TestMiddlewareContext(t *testing.T) {
	var received context.Context // 暂存依赖实际收到的上下文，以便请求后检查。
	engine := reviewerFunc(func(ctx context.Context, _ model.ReviewInput) (model.ReviewResult, error) {
		received = ctx
		deadline, ok := ctx.Deadline() // 中间件应当设置截止时间，而不只是声明一个常量。
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
			t.Errorf("unexpected request deadline: %v present=%v", deadline, ok)
		}
		return model.ReviewResult{Summary: "context test"}, nil
	})
	svc := service.New(testutil.NewRepository(), engine, time.Second)
	router := handler.NewRouter(svc, metricsStub{}, log.New(io.Discard, "", 0), 5*time.Second)
	response := send(router, http.MethodPost, "/reviews", `{"code":"x"}`, "application/json")
	if response.Code != 201 || received == nil || !errors.Is(received.Err(), context.Canceled) {
		t.Fatalf("request must release its context after returning: status=%d context=%v", response.Code, received)
	}
}
