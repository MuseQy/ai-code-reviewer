package integration_test

import (
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/service"
)

func TestDashboardMetricsPostgreSQL(t *testing.T) {
	db, opts := isolatedDB(t)
	mustMigrate(t, db)

	// Give the HTTP handler a separate pool with read-only transactions in the same private schema.
	u, err := url.Parse(opts.URL)
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	q := u.Query()
	q.Set("default_transaction_read_only", "on")
	u.RawQuery = q.Encode()
	opts.URL = u.String()
	readDB, err := database.Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer readDB.Close()
	repo := repository.NewPostgres(readDB, opts.Timeout)
	server := httptest.NewServer(handler.NewRouter(service.NewAsync(repo), repo, log.New(io.Discard, "", 0), time.Second*5))
	defer server.Close()
	fetch := func() model.DashboardMetrics {
		t.Helper()
		resp, err := server.Client().Get(server.URL + "/api/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m model.DashboardMetrics
		if resp.StatusCode != 200 {
			t.Fatalf("metrics HTTP status = %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	seed := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	if empty := fetch(); empty != (model.DashboardMetrics{}) {
		t.Fatalf("unexpected empty database snapshot: %+v", empty)
	}

	seed(`INSERT INTO review_tasks(id, language, code, status, error_code, error_message) VALUES
		('pending','go','x','pending',NULL,NULL), ('running','go','x','running',NULL,NULL),
		('old','go','x','completed',NULL,NULL), ('demo','go','x','completed',NULL,NULL),
		('retry','go','x','completed',NULL,NULL), ('failed','go','x','failed','upstream','test failure')`)
	// A legacy report has no plan and no ledger. Its summary tokens must never be added to the ledger.
	seed(`INSERT INTO review_results(task_id,summary,provider,model,prompt_version,latency_ms,
		prompt_tokens,completion_tokens,total_tokens,optimization) VALUES
		('old','old','openai-compatible','fixture','v1',0,9000,999,9999,NULL),
		('demo','demo','demo','demo','v1',0,NULL,NULL,NULL,
		 '{"baseline_estimated_prompt_tokens":1000,"planned_estimated_prompt_tokens":600,"skipped":[{"path":"a"},{"path":"b"}]}'),
		('retry','retry','openai-compatible','fixture','v1',0,40,5,45,
		 '{"baseline_estimated_prompt_tokens":500,"planned_estimated_prompt_tokens":450,"skipped":null}')`)
	seed(`INSERT INTO review_calls(task_id,attempt,chunk,status,record) VALUES
		('demo',1,1,'succeeded','{"metadata":{"provider":"demo","usage":null},"estimated_cost_usd":null}'),
		('running',2,1,'started','{}')`)
	m := fetch()
	wantTasks := model.TaskCounts{Total: 6, Pending: 1, Running: 1, Completed: 3, Failed: 1}
	if m.Tasks != wantTasks || m.Optimization.ReportsWithPlan != 2 || m.Optimization.SkippedFiles != 2 {
		t.Fatalf("task or plan count differs: %+v", m)
	}
	if m.Calls != (model.CallTotals{TotalCalls: 2, UnknownUsageCalls: 2}) {
		t.Fatalf("demo and unfinished intents should have unknown usage and cost: %+v", m.Calls)
	}
	seed(`INSERT INTO review_calls(task_id,attempt,chunk,status,record) VALUES
		('failed',1,1,'failed','{"metadata":{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}},"estimated_cost_usd":"0.000000"}')`)
	zero := fetch().Calls
	if zero.TotalTokens == nil || *zero.TotalTokens != 0 || zero.KnownUsageCalls != 1 || zero.KnownCostCalls != 1 ||
		zero.EstimatedCostUSD == nil || *zero.EstimatedCostUSD != "0.000000" {
		t.Fatalf("known zero must survive the SQL and JSON round trip: %+v", zero)
	}
	seed(`INSERT INTO review_calls(task_id,attempt,chunk,status,record) VALUES
		('retry',1,1,'failed','{"metadata":{"usage":{"prompt_tokens":60,"completion_tokens":5,"total_tokens":65}},"estimated_cost_usd":"0.000000000002"}'),
		('retry',2,1,'succeeded','{"metadata":{"usage":{"prompt_tokens":40,"completion_tokens":5,"total_tokens":45}},"estimated_cost_usd":"0.000000000003"}'),
		('running',1,1,'failed','{"metadata":{"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}}'),
		('failed',2,1,'failed','{"metadata":{"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}}')`)
	m = fetch()
	o, c := m.Optimization, m.Calls
	if m.Tasks != wantTasks || o.SkippedFiles != 2 || o.ReportsWithPlan != 2 ||
		o.BaselineEstimated == nil || *o.BaselineEstimated != 1500 || o.PlannedEstimated == nil || *o.PlannedEstimated != 1050 {
		t.Fatalf("calls multiplied tasks or estimates: tasks=%+v plan=%+v", m.Tasks, o)
	}
	if c.TotalCalls != 7 || c.KnownUsageCalls != 5 || c.UnknownUsageCalls != 2 || c.KnownCostCalls != 3 ||
		c.PromptTokens == nil || *c.PromptTokens != 110 || c.CompletionTokens == nil || *c.CompletionTokens != 15 ||
		c.TotalTokens == nil || *c.TotalTokens != 125 || c.EstimatedCostUSD == nil || *c.EstimatedCostUSD != "0.000000000005" {
		t.Fatalf("incorrect totals across chunks and attempts: %+v", c)
	}
	// Only retry (110) and failed (5) have complete usage. The running task contributes 10 to the sum only.
	if c.TasksWithCompleteUsage != 2 || c.MeanKnownTokensPerTask == nil || *c.MeanKnownTokensPerTask != 57.5 {
		t.Fatalf("incorrect complete-task denominator: %+v", c)
	}

	// Verify tier routing metrics:
	// - unit 1: cheap succeeded (cost 0.00020000)
	// - unit 2: cheap failed + escalated to flagship succeeded (cheap cost 0.00010000, flagship cost 0.00500000)
	// - unit 3: flagship direct succeeded (cost 0.00400000)
	// - unit 4: flagship direct failed (cost 0.00100000)
	seed(`INSERT INTO review_calls(task_id,attempt,chunk,tier,status,record) VALUES
		('old',1,1,'cheap','succeeded','{"tier":"cheap","metadata":{"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}},"estimated_cost_usd":"0.00020000"}'),
		('old',1,2,'cheap','failed','{"tier":"cheap","escalated":true,"escalation_reason":"invalid_model_output","metadata":{"usage":{"prompt_tokens":80,"completion_tokens":10,"total_tokens":90}},"estimated_cost_usd":"0.00010000"}'),
		('old',1,2,'flagship','succeeded','{"tier":"flagship","escalated_from":"cheap","metadata":{"usage":{"prompt_tokens":80,"completion_tokens":40,"total_tokens":120}},"estimated_cost_usd":"0.00500000"}'),
		('old',1,3,'flagship','succeeded','{"tier":"flagship","metadata":{"usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":250}},"estimated_cost_usd":"0.00400000"}'),
		('old',1,4,'flagship','failed','{"tier":"flagship","metadata":{"usage":{"prompt_tokens":50,"completion_tokens":10,"total_tokens":60}},"estimated_cost_usd":"0.00100000"}')`)
	rm := fetch().Routing
	if rm.RoutedUnits != 4 || rm.CheapInitial != 2 || rm.CheapFinal != 1 || rm.FlagshipDirect != 2 || rm.EscalatedUnits != 1 {
		t.Fatalf("unexpected routing counts: %+v", rm)
	}
	if rm.CheapHitRate == nil || *rm.CheapHitRate != 50 || rm.CheapFinalRate == nil || *rm.CheapFinalRate != 25 || rm.EscalationRate == nil || *rm.EscalationRate != 50 {
		t.Fatalf("unexpected routing rates: %+v", rm)
	}
	if rm.Cheap.TotalCalls != 2 || rm.Cheap.SucceededCalls != 1 || rm.Cheap.FailedCalls != 1 || rm.Cheap.FailureRate == nil || *rm.Cheap.FailureRate != 50 ||
		rm.Cheap.EstimatedCostUSD == nil || *rm.Cheap.EstimatedCostUSD != "0.00030000" {
		t.Fatalf("unexpected cheap tier metrics: %+v", rm.Cheap)
	}
	if rm.Flagship.TotalCalls != 3 || rm.Flagship.SucceededCalls != 2 || rm.Flagship.FailedCalls != 1 || rm.Flagship.FailureRate == nil ||
		*rm.Flagship.FailureRate < 33.3 || *rm.Flagship.FailureRate > 33.4 ||
		rm.Flagship.EstimatedCostUSD == nil || *rm.Flagship.EstimatedCostUSD != "0.01000000" {
		t.Fatalf("unexpected flagship tier metrics: %+v", rm.Flagship)
	}
}
