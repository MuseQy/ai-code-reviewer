package repository

import (
	"context"
	"database/sql"
	"errors"

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

type deliveryQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func findDelivery(ctx context.Context, db deliveryQueryer, delivery, fingerprint string) (model.Review, error) {
	var receipt model.Review
	var saved string
	err := db.QueryRowContext(ctx, `SELECT d.fingerprint, t.id, t.status
        FROM github_deliveries d JOIN review_tasks t ON t.id=d.task_id
        WHERE d.delivery_id=$1`, delivery).Scan(&saved, &receipt.ID, &receipt.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Review{}, model.ErrNotFound
	}
	if err != nil {
		return model.Review{}, database.SafeError("read delivery", err)
	}
	if saved != fingerprint {
		return model.Review{}, model.ErrDeliveryConflict
	}
	receipt.Replayed = true
	return receipt, nil // 只查接收凭据；完整报告由 GET /reviews/{id} 查询。
}

func (p *PostgresRepository) FindDelivery(ctx context.Context, delivery, fingerprint string) (model.Review, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return findDelivery(ctx, p.db, delivery, fingerprint)
}

func (p *PostgresRepository) SubmitDelivery(ctx context.Context, task model.Review, fingerprint string) (model.Review, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if task.Source == nil {
		return model.Review{}, model.ErrInvalidInput
	}
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.Review{}, database.SafeError("begin delivery", err)
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO github_deliveries(delivery_id,fingerprint,task_id)
        VALUES ($1,$2,$3) ON CONFLICT (delivery_id) DO NOTHING RETURNING task_id`,
		task.Source.DeliveryID, fingerprint, task.ID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// 并发 INSERT 会等对方提交/回滚；READ COMMITTED 下下一条 SELECT 看得到已提交行。
		// 不能“先查不存在，再直接插入”：两个进程可能同时查到不存在。
		return findDelivery(ctx, tx, task.Source.DeliveryID, fingerprint)
	}
	if err != nil {
		return model.Review{}, database.SafeError("reserve delivery", err)
	}
	if err := insertTaskTx(ctx, tx, task); err != nil {
		return model.Review{}, err
	}
	if err := tx.Commit(); err != nil {
		// 提交响应丢失时结果未知；重试相同 delivery，由唯一键找回同一个任务。
		return model.Review{}, database.SafeError("commit delivery", err)
	}
	return task, nil // delivery + task + outbox 三张表一起提交成功。
}
