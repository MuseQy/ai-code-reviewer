package repository

import (
	"context"
	_ "embed"
	"time"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

//go:embed metrics.sql
var metricsQuery string

// Metrics uses one SELECT so concurrent worker commits cannot split the aggregates across snapshots.
func (p *PostgresRepository) Metrics(ctx context.Context) (model.DashboardMetrics, error) {
	return p.MetricsSince(ctx, nil)
}

// MetricsSince aggregates metrics for tasks/calls starting at or after since (nil means all-time).
func (p *PostgresRepository) MetricsSince(ctx context.Context, since *time.Time) (model.DashboardMetrics, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var sinceArg any
	if since != nil {
		sinceArg = since.UTC()
	}
	var m model.DashboardMetrics
	t, o, c, r := &m.Tasks, &m.Optimization, &m.Calls, &m.Routing
	ch, fl := &r.Cheap, &r.Flagship
	err := p.db.QueryRowContext(ctx, metricsQuery, sinceArg).Scan(
		&t.Total, &t.Pending, &t.Running, &t.Completed, &t.Failed,
		&o.ReportsWithPlan, &o.SkippedFiles, &o.BaselineEstimated, &o.PlannedEstimated,
		&c.TotalCalls, &c.KnownUsageCalls, &c.UnknownUsageCalls, &c.PromptTokens, &c.CompletionTokens, &c.TotalTokens,
		&c.KnownCostCalls, &c.EstimatedCostUSD, &c.TasksWithCompleteUsage, &c.MeanKnownTokensPerTask,
		&r.RoutedUnits, &r.CheapInitial, &r.CheapFinal, &r.FlagshipDirect, &r.EscalatedUnits,
		&r.CheapHitRate, &r.CheapFinalRate, &r.EscalationRate,
		&ch.TotalCalls, &ch.SucceededCalls, &ch.FailedCalls, &ch.FailureRate,
		&ch.KnownUsageCalls, &ch.PromptTokens, &ch.CompletionTokens, &ch.TotalTokens, &ch.KnownCostCalls, &ch.EstimatedCostUSD,
		&fl.TotalCalls, &fl.SucceededCalls, &fl.FailedCalls, &fl.FailureRate,
		&fl.KnownUsageCalls, &fl.PromptTokens, &fl.CompletionTokens, &fl.TotalTokens, &fl.KnownCostCalls, &fl.EstimatedCostUSD,
	)
	if err != nil {
		return model.DashboardMetrics{}, database.SafeError("read dashboard metrics", err)
	}
	return m, nil
}
