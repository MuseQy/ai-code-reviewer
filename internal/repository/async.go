package repository

import (
	"context"      // 每个事务有明确的生命周期。
	"database/sql" // 区分未找到可领取行和数据库故障。
	"errors"       // errors.Is 保留包装错误的判断能力。
	"time"         // 租约和退避以时长传入 SQL。

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

const MaxAttempts = 3 // 最多执行三次，包含第一次；不是“第一次加三次重试”。

// Claim 原子领取到期 pending 任务。重复消息、尚未到期、正在执行、已有终态都领取不到。
// 返回的仓库副本携带本次 attempt；共享连接池，但绝不修改基础仓库，避免数据竞争。
func (p *PostgresRepository) Claim(ctx context.Context, id string, lease time.Duration) (*PostgresRepository, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var attempt int
	err := p.db.QueryRowContext(ctx, `UPDATE review_tasks
		SET status='running', attempts=attempts+1,
		lease_until=clock_timestamp()+($2 * interval '1 millisecond'), updated_at=clock_timestamp()
		WHERE id=$1 AND status='pending' AND next_attempt_at<=clock_timestamp() AND attempts<3
		RETURNING attempts`, id, lease.Milliseconds()).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrStateConflict
	} // 没赢得执行权就不能调用模型。
	if err != nil {
		return nil, database.SafeError("claim task", err)
	}
	scoped := *p // 复制结构体；db 仍指向同一个并发安全的连接池。
	scoped.attempt = attempt
	return &scoped, nil
}

// RenewLease 在长任务（如多 Chunk LLM 审查）执行期间由心跳协程定期调用，延长当前 attempt 的租约截止时间。
// 仅当任务仍为 running、attempt 一致且尚未过期时才允许续期，避免抢占已被恢复的新执行者。
func (p *PostgresRepository) RenewLease(ctx context.Context, id string, lease time.Duration) error {
	if p.attempt <= 0 {
		return model.ErrStateConflict
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	result, err := p.db.ExecContext(ctx, `UPDATE review_tasks
		SET lease_until=clock_timestamp()+($3 * interval '1 millisecond'), updated_at=clock_timestamp()
		WHERE id=$1 AND status='running' AND attempts=$2 AND lease_until>clock_timestamp()`,
		id, p.attempt, lease.Milliseconds())
	return changedOne(result, err)
}

// checkLease 让原 Service.Process 复用领取凭据；不再把 pending 二次改成 running。
func (p *PostgresRepository) checkLease(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var valid bool
	err := p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_tasks
		WHERE id=$1 AND status='running' AND attempts=$2 AND lease_until>clock_timestamp())`, id, p.attempt).Scan(&valid)
	if err != nil {
		return database.SafeError("check lease", err)
	}
	if !valid {
		return model.ErrStateConflict
	}
	return nil
}

// Retryable 明确区分可恢复故障与确定性错误；自动重试可能再次产生模型费用。
func Retryable(code string) bool {
	switch code {
	case "github_error", "github_busy", "upstream_error", "upstream_busy", "request_timeout", "request_canceled":
		return true // 网络、上游限流或超时可能恢复；受总次数限制。
	default:
		return false // 非法输出、超大 Diff、未知内部错误不会无意义重试。
	}
}

// finishFailure 在同一事务里安排重试或最终失败，并写对应的 Outbox。
// 原消息随后才 Ack；即使 Ack 前崩溃，也能通过状态与 Outbox 安全处理重复。
func (p *PostgresRepository) finishFailure(ctx context.Context, id string, failure model.Failure) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return database.SafeError("begin failure", err)
	}
	defer tx.Rollback()
	kind, state := "dead", model.StatusFailed // 默认是最终失败，发往 DLQ。
	var errorCode, errorMessage any = failure.Code, failure.Message
	delay := time.Duration(0)
	if p.attempt < MaxAttempts && Retryable(failure.Code) {
		kind, state = "review", model.StatusPending
		errorCode, errorMessage = nil, nil                        // 旧表 CHECK 要求非 failed 的 error_* 为 NULL。
		delay = 5 * time.Second * time.Duration(1<<(p.attempt-1)) // 第一次失败等 5s，第二次等 10s。
	}
	changed, err := tx.ExecContext(ctx, `UPDATE review_tasks SET status=$3,
		error_code=$4, error_message=$5, last_error_code=$6, lease_until=NULL,
		next_attempt_at=clock_timestamp()+($7 * interval '1 millisecond'), updated_at=clock_timestamp()
		WHERE id=$1 AND status='running' AND attempts=$2 AND lease_until>clock_timestamp()`,
		id, p.attempt, state, errorCode, errorMessage, failure.Code, delay.Milliseconds())
	if err := changedOne(changed, err); err != nil {
		return err
	} // 过期或旧 attempt 不能安排新消息。
	if err := insertEvent(ctx, tx, id, kind, p.attempt); err != nil {
		return err
	}
	return database.SafeError("commit failure", tx.Commit())
}

// insertEvent 直接从任务行取重试时间，防止 Go 与 SQL 计算出两个不同的调度时间。
func insertEvent(ctx context.Context, tx *sql.Tx, id, kind string, generation int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO review_outbox(task_id,kind,generation,available_at)
		SELECT id,$2,$3,next_attempt_at FROM review_tasks WHERE id=$1`, id, kind, generation)
	return database.SafeError("insert next event", err)
}

// RecoverOne 由发布器定期调用；只恢复一条真正过期的 running，不重置仍在工作的实例。
// SQL 行锁保证恢复与旧 Worker 终态提交互斥；attempt 与 lease 条件阻止旧执行者后来写回。
func (p *PostgresRepository) RecoverOne(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, database.SafeError("begin recovery", err)
	}
	defer tx.Rollback()
	var id string
	var attempt int
	err = tx.QueryRowContext(ctx, `SELECT id,attempts FROM review_tasks
		WHERE status='running' AND lease_until<=clock_timestamp()
		ORDER BY lease_until LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} // 当前没有需要恢复的任务。
	if err != nil {
		return false, database.SafeError("find expired task", err)
	}
	state, kind := model.StatusPending, "review"
	var code, message any // 默认 nil，与 pending 的 CHECK 兼容。
	if attempt >= MaxAttempts {
		state, kind = model.StatusFailed, "dead"
		code, message = "attempts_exhausted", "执行租约到期且次数已用尽"
	}
	_, err = tx.ExecContext(ctx, `UPDATE review_tasks SET status=$2, lease_until=NULL,
		error_code=$3,error_message=$4,last_error_code='lease_expired',
		next_attempt_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1`, id, state, code, message)
	if err != nil {
		return false, database.SafeError("recover task", err)
	}
	if err := insertEvent(ctx, tx, id, kind, attempt); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, database.SafeError("commit recovery", err)
	}
	return true, nil
}
