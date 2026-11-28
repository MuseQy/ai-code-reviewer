package handler_test // 验证 HTTP 持久化接口契约，数据库事务由 integration 单独验收。

import (
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
	"encoding/json" // 解码失败 task_id 和历史页。
	"io"            // 丢弃测试日志。
	"log"           // 组装 Handler。
	"net/http"      // 状态码与请求方法。
	"testing"       // 测试断言。
	"time"          // 本地测试超时。
)

func TestFailedPostHasQueryableTask(t *testing.T) {
	svc := service.New(testutil.NewRepository(), reviewer.NewFailureDemo(), time.Second)
	router := handler.NewRouter(svc, metricsStub{}, log.New(io.Discard, "", 0), time.Second)
	response := send(router, http.MethodPost, "/reviews", `{"code":"x","repo":"a/b","file":"a.go"}`, "application/json")
	var failure struct {
		Error struct {
			Code   string `json:"code"`
			TaskID string `json:"task_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if response.Code != 502 || failure.Error.TaskID == "" || response.Header().Get("Location") != "/reviews/"+failure.Error.TaskID {
		t.Fatalf("response=%s", response.Body.String())
	}
	fetched := send(router, http.MethodGet, response.Header().Get("Location"), "", "")
	var task model.Review
	if err := json.Unmarshal(fetched.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if fetched.Code != 200 || task.Status != model.StatusFailed || task.Result != nil || task.Error.Code != "upstream_error" {
		t.Fatalf("task=%+v", task)
	}
	history := send(router, http.MethodGet, "/reviews?status=failed&limit=1&offset=0", "", "")
	var page model.ReviewPage
	if err := json.Unmarshal(history.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != task.ID || page.HasMore {
		t.Fatalf("history=%s err=%v", history.Body.String(), err)
	}
}

func TestHistoryInputBoundaries(t *testing.T) {
	router := newRouter()
	for _, query := range []string{"limit=0", "limit=101", "limit=-1", "limit=x", "limit=", "offset=-1", "offset=10001", "offset=x", "status=unknown", "limit=1&limit=2", "unknown=value", "status=completed;limit=1", "status=%ZZ"} {
		response := send(router, http.MethodGet, "/reviews?"+query, "", "")
		if response.Code != 400 {
			t.Errorf("query=%s status=%d", query, response.Code)
		}
	}
	for _, path := range []string{"/reviews", "/reviews?status=pending", "/ready"} {
		response := send(router, http.MethodGet, path, "", "")
		if response.Code != 200 {
			t.Errorf("path=%s status=%d", path, response.Code)
		}
	}
}
