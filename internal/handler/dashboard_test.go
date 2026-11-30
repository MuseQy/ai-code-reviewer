package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

type metricsStub struct {
	snapshot model.DashboardMetrics
	err      error
}

func (m metricsStub) Metrics(context.Context) (model.DashboardMetrics, error) {
	return m.snapshot, m.err
}

func TestDashboardManagementRoutes(t *testing.T) {
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	svc := service.NewAsync(testutil.NewRepository())
	reader := metricsStub{snapshot: model.DashboardMetrics{Tasks: model.TaskCounts{Total: 3, Running: 3}}}
	admin := handler.NewRouter(svc, reader, logger, time.Second)
	webhook := handler.NewWebhookRouter(svc, logger, "test-only-webhook-secret", nil, time.Second)
	index := send(admin, "GET", "/", "", "")
	alias := send(admin, "GET", "/ui", "", "")
	if index.Code != 200 || alias.Code != 200 || index.Body.String() != alias.Body.String() ||
		!strings.HasPrefix(index.Header().Get("Content-Type"), "text/html") || !strings.Contains(index.Body.String(), "<!doctype html>") {
		t.Fatal("expected the same embedded HTML on both management paths")
	}
	for _, path := range []string{"/", "/ui", "/api/metrics"} {
		if got := send(webhook, "GET", path, "", "").Code; got != 404 {
			t.Errorf("webhook GET %s = %d, want 404", path, got)
		}
		if got := send(admin, "POST", path, "", "").Code; got != 405 {
			t.Errorf("management POST %s = %d, want 405", path, got)
		}
	}
	for _, path := range []string{"/ui/", "/api/other", "/web/index.html"} {
		if got := send(admin, "GET", path, "", "").Code; got != 404 {
			t.Errorf("management GET %s = %d, want 404", path, got)
		}
	}
	response := send(admin, "GET", "/api/metrics", "", "")
	var payload map[string]map[string]any
	if response.Code != 200 || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") ||
		json.Unmarshal(response.Body.Bytes(), &payload) != nil || payload["tasks"]["total"] != float64(3) {
		t.Fatal("invalid metrics response")
	}
	for _, key := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "estimated_cost_usd", "mean_known_tokens_per_task"} {
		if value, present := payload["calls"][key]; !present || value != nil {
			t.Errorf("calls.%s must be explicitly null", key)
		}
	}
	if value := payload["calls"]["known_usage_calls"]; value != float64(0) {
		t.Errorf("known_usage_calls = %v, want 0", value)
	}
	for _, key := range []string{"cheap_hit_rate", "cheap_final_rate", "escalation_rate"} {
		if value, present := payload["routing"][key]; !present || value != nil {
			t.Errorf("routing.%s must be explicitly null", key)
		}
	}
	if value := payload["routing"]["routed_units"]; value != float64(0) {
		t.Errorf("routing.routed_units = %v, want 0", value)
	}
}

func TestDashboardMetricsFailureIsRedacted(t *testing.T) {
	const private = "private-sentinel-must-stay-out-of-http-and-logs"
	t.Setenv("LLM_API_KEY", private)
	t.Setenv("GITHUB_TOKEN", private)
	t.Setenv("DATABASE_URL", "postgres://"+private+"@localhost/test")
	var logs bytes.Buffer
	svc := service.NewAsync(testutil.NewRepository())
	admin := handler.NewRouter(svc, metricsStub{err: errors.New(private)}, log.New(&logs, "", 0), time.Second)
	for _, path := range []string{"/", "/ui", "/api/metrics"} {
		response := send(admin, "GET", path, "", "")
		if strings.Contains(response.Body.String(), private) || strings.Contains(logs.String(), private) {
			t.Fatalf("private configuration exposed at %s", path)
		}
		if path == "/api/metrics" && (response.Code != http.StatusServiceUnavailable ||
			!strings.Contains(response.Body.String(), "metrics_unavailable")) {
			t.Fatal("expected a safe 503 instead of an empty successful snapshot")
		}
	}
}

type windowedMetricsStub struct {
	metricsStub
	lastSince *time.Time
}

func (m *windowedMetricsStub) MetricsSince(_ context.Context, since *time.Time) (model.DashboardMetrics, error) {
	m.lastSince = since
	return m.snapshot, m.err
}

func TestDashboardMetricsWindowParameter(t *testing.T) {
	svc := service.NewAsync(testutil.NewRepository())
	reader := &windowedMetricsStub{metricsStub: metricsStub{snapshot: model.DashboardMetrics{Tasks: model.TaskCounts{Total: 2}}}}
	admin := handler.NewRouter(svc, reader, nil, time.Second)

	if got := send(admin, "GET", "/api/metrics?window=24h", "", "").Code; got != http.StatusOK {
		t.Fatalf("window=24h status = %d, want 200", got)
	}
	if reader.lastSince == nil || time.Since(*reader.lastSince) < 23*time.Hour || time.Since(*reader.lastSince) > 25*time.Hour {
		t.Fatalf("unexpected since cutoff: %v", reader.lastSince)
	}
	reader.lastSince = nil
	if got := send(admin, "GET", "/api/metrics?window=all", "", "").Code; got != http.StatusOK || reader.lastSince != nil {
		t.Fatalf("window=all should route to full Metrics(), status=%d since=%v", got, reader.lastSince)
	}
	for _, bad := range []string{"/api/metrics?window=99y", "/api/metrics?foo=1", "/api/metrics?window=24h&window=7d"} {
		if got := send(admin, "GET", bad, "", "").Code; got != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", bad, got)
		}
	}
}
