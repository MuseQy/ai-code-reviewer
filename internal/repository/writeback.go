package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

const MaxWritebackAttempts = 3

// DeliverWriteback 短事务领取一条待回写的已完成 PR 任务（不持锁等待 GitHub HTTP），
// 调用外部回写后再短事务落库结果：成功标 posted，PR 已推进标 stale，临时失败按退避保留 pending。
// taskID 非空时仅领取指定任务（供 Worker 完成审查后立即投递）；为空时按到期时间用 SKIP LOCKED 领取一条（供 Relay 补发）。
func (p *PostgresRepository) DeliverWriteback(
	ctx context.Context,
	taskID string,
	lease time.Duration,
	post func(context.Context, model.Review) error,
) (bool, error) {
	if lease <= 0 {
		lease = 30 * time.Second
	}
	claimedID, attempt, ok, err := p.claimWriteback(ctx, taskID, lease)
	if err != nil || !ok {
		return ok, err
	}
	task, err := p.GetByID(ctx, claimedID)
	if err != nil {
		return true, err
	}
	if task.Source == nil || task.Result == nil || task.Source.Event != "pull_request" || task.Source.PRNumber < 1 {
		_ = p.finishWriteback(context.WithoutCancel(ctx), claimedID, attempt, model.ErrInvalidInput)
		return true, nil
	}
	postErr := post(ctx, task)
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.timeout)
	defer cancel()
	if err := p.finishWriteback(finishCtx, claimedID, attempt, postErr); err != nil {
		return true, err
	}
	return true, nil
}

func (p *PostgresRepository) claimWriteback(ctx context.Context, taskID string, lease time.Duration) (string, int, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, false, database.SafeError("begin writeback claim", err)
	}
	defer tx.Rollback()

	var id string
	var attempts int
	if taskID == "" {
		// 清理最后一次尝试期间进程崩溃导致租约过期但仍滞留 pending 的回写任务。
		// 注意：不修改 review_tasks.updated_at，避免影响 PreviousReview 按任务完成时间筛选历史报告。
		if _, err := tx.ExecContext(ctx, `UPDATE review_tasks
			SET writeback_status = 'failed',
			    writeback_error = 'attempts_exhausted',
			    writeback_next_at = NULL
			WHERE id IN (
				SELECT id FROM review_tasks
				WHERE status = 'completed' AND writeback_status = 'pending'
				  AND writeback_next_at <= clock_timestamp() AND writeback_attempts >= $1
				LIMIT 10 FOR UPDATE SKIP LOCKED
			)`, MaxWritebackAttempts); err != nil {
			return "", 0, false, database.SafeError("expire exhausted writebacks", err)
		}
	}
	if taskID != "" {
		err = tx.QueryRowContext(ctx, `SELECT id, writeback_attempts FROM review_tasks
			WHERE id = $1 AND status = 'completed' AND writeback_status = 'pending'
			  AND writeback_next_at <= clock_timestamp() AND writeback_attempts < $2
			FOR UPDATE SKIP LOCKED`, taskID, MaxWritebackAttempts).Scan(&id, &attempts)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT id, writeback_attempts FROM review_tasks
			WHERE status = 'completed' AND writeback_status = 'pending'
			  AND writeback_next_at <= clock_timestamp() AND writeback_attempts < $1
			ORDER BY writeback_next_at, id LIMIT 1
			FOR UPDATE SKIP LOCKED`, MaxWritebackAttempts).Scan(&id, &attempts)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, database.SafeError("find pending writeback", err)
	}
	nextAttempt := attempts + 1
	// 回写调度不覆盖 review_tasks.updated_at，确保已完成任务的 updated_at 仍严格代表审查完成时间。
	if _, err := tx.ExecContext(ctx, `UPDATE review_tasks
		SET writeback_attempts = $2,
		    writeback_next_at = clock_timestamp() + ($3 * interval '1 millisecond')
		WHERE id = $1`, id, nextAttempt, lease.Milliseconds()); err != nil {
		return "", 0, false, database.SafeError("claim writeback", err)
	}
	if err := tx.Commit(); err != nil {
		return "", 0, false, database.SafeError("commit writeback claim", err)
	}
	return id, nextAttempt, true, nil
}

func (p *PostgresRepository) finishWriteback(ctx context.Context, taskID string, attempt int, postErr error) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	status := "posted"
	errCode := ""
	var delayMS any // SQL NULL 表示不再调度重试。

	if postErr != nil {
		switch {
		case errors.Is(postErr, model.ErrPRHeadStale):
			status = "stale"
			errCode = "pr_head_stale"
		case isRetryableWriteback(postErr) && attempt < MaxWritebackAttempts:
			status = "pending"
			errCode = writebackErrorCode(postErr)
			delay := 5 * time.Second * time.Duration(1<<(attempt-1))
			delayMS = delay.Milliseconds()
		default:
			status = "failed"
			errCode = writebackErrorCode(postErr)
		}
	}

	_, err := p.db.ExecContext(ctx, `UPDATE review_tasks
		SET writeback_status = $3,
		    writeback_error = $4,
		    writeback_next_at = CASE WHEN $5::bigint IS NULL THEN NULL ELSE clock_timestamp() + ($5::bigint * interval '1 millisecond') END
		WHERE id = $1 AND writeback_status = 'pending' AND writeback_attempts = $2`,
		taskID, attempt, status, errCode, delayMS)
	return database.SafeError("finish writeback", err)
}

func isRetryableWriteback(err error) bool {
	return errors.Is(err, model.ErrGitHub) || errors.Is(err, model.ErrGitHubBusy) || errors.Is(err, context.DeadlineExceeded)
}

func writebackErrorCode(err error) string {
	switch {
	case errors.Is(err, model.ErrPRHeadStale):
		return "pr_head_stale"
	case errors.Is(err, model.ErrGitHubBusy):
		return "github_busy"
	case errors.Is(err, context.DeadlineExceeded):
		return "request_timeout"
	case errors.Is(err, model.ErrGitHub):
		return "github_error"
	default:
		return "writeback_failed"
	}
}
