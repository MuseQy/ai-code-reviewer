package repository

import (
	"context"
	"database/sql"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

// PreviousReview 只依据已领取任务的身份做关联，模型不能指定其他 PR。
// 仅可见当前任务创建前就已完成的报告，避免重试读到后续提交的结果。
func (p *PostgresRepository) PreviousReview(ctx context.Context, taskID string) (*model.PreviousReview, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var prev model.PreviousReview
	err := p.db.QueryRowContext(ctx, `
        SELECT prior.github_source->>'head_sha', left(r.summary, 800)
        FROM review_tasks cur
        JOIN review_tasks prior ON prior.github_source->>'repo'=cur.github_source->>'repo'
            AND prior.github_source->>'pr_number'=cur.github_source->>'pr_number'
            AND prior.github_source->>'event'='pull_request'
            AND prior.github_source->>'head_sha'<>cur.github_source->>'head_sha'
            AND prior.updated_at < cur.created_at AND prior.status='completed'
        JOIN review_results r ON r.task_id=prior.id
        WHERE cur.id=$1 AND cur.github_source->>'event'='pull_request'
            AND cur.status='running' AND cur.attempts=$2 AND cur.lease_until>clock_timestamp()
        ORDER BY prior.created_at DESC, prior.id DESC LIMIT 1`, taskID, p.attempt).Scan(&prev.HeadSHA, &prev.Summary)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, database.SafeError("previous PR review", err)
	}
	return &prev, nil
}
