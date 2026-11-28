package handler_test

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

type panickingService struct {
	handler.ReviewService
}

func (p panickingService) GetByID(context.Context, string) (model.Review, error) {
	panic("super-secret-panic-detail")
}

func TestPanicRecoveryReturnsSafeJSON500(t *testing.T) {
	var logs bytes.Buffer
	svc := panickingService{ReviewService: service.NewAsync(testutil.NewRepository())}
	router := handler.NewRouter(svc, nil, log.New(&logs, "", 0), time.Second)

	rec := send(router, http.MethodGet, "/reviews/review-boom", "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "internal_error") || strings.Contains(rec.Body.String(), "super-secret-panic-detail") {
		t.Fatalf("unsafe panic response: %s", rec.Body.String())
	}
	if !strings.Contains(logs.String(), "panic recovered") {
		t.Fatalf("expected panic to be logged, got: %s", logs.String())
	}
}

func TestNilMetricsReturns503WithoutPanic(t *testing.T) {
	svc := service.NewAsync(testutil.NewRepository())
	router := handler.NewRouter(svc, nil, nil, time.Second)

	rec := send(router, http.MethodGet, "/api/metrics", "", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "metrics_unavailable") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestBearerAuthMiddleware(t *testing.T) {
	const token = "admin-secret-token-123"
	svc := service.NewAsync(testutil.NewRepository())
	reader := metricsStub{snapshot: model.DashboardMetrics{Tasks: model.TaskCounts{Total: 1}}}
	router := handler.NewRouterWithAuth(svc, reader, nil, time.Second, token)

	// 健康探针与静态页面壳保持放行。
	for _, path := range []string{"/health", "/ready", "/", "/ui"} {
		rec := send(router, http.MethodGet, path, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("public path %s returned %d", path, rec.Code)
		}
	}

	// 未携带或错误 Token 访问敏感 API 返回 401。
	for _, authHeader := range []string{"", "Bearer wrong-token", "Basic abc"} {
		req := httptest.NewRequest(http.MethodGet, "/api/metrics", nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "unauthorized") {
			t.Fatalf("auth=%q status=%d body=%s", authHeader, rec.Code, rec.Body.String())
		}
	}

	// 携带正确 Bearer Token 访问成功。
	for _, path := range []string{"/api/metrics", "/reviews"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authorized GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}
