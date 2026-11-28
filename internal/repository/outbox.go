package repository

import (
	"context"       // 同一个短超时覆盖取待发事件、发布确认和提交。
	"database/sql"  // sql.ErrNoRows 表示本轮无事件。
	"encoding/json" // 只把小消息编码为 JSON，不把源码塞入队列。
	"errors"        // 匹配查询结果。
	"strconv"       // Outbox 数字 ID 转换成 RabbitMQ MessageId。

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

// PublishFunc 隔离 SQL 与具体 MQ 库；测试能模拟确认失败，Repository 不导入 amqp。
type PublishFunc func(ctx context.Context, kind, messageID string, body []byte) error

// DispatchOne 锁住一条到期 Outbox → 等待 RabbitMQ 确认 → 标记已发 → 提交。
// 工程取舍：持有一根 DB 连接等待有界 MQ Publisher Confirm（默认最多 3s），不跨 LLM 调用持锁。
// 多发布器用 SKIP LOCKED 跳过别人锁住的行。更高吞吐时可改成“短事务领取发布租约”。
func (p *PostgresRepository) DispatchOne(ctx context.Context, publish PublishFunc) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, database.SafeError("begin dispatch", err)
	}
	defer tx.Rollback() // 发布失败不标记 published，下轮仍能找到它。
	var eventID int64
	var taskID, kind string
	err = tx.QueryRowContext(ctx, `SELECT id,task_id,kind FROM review_outbox
		WHERE published_at IS NULL AND available_at<=clock_timestamp()
		ORDER BY available_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&eventID, &taskID, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, database.SafeError("read outbox", err)
	}
	body, err := json.Marshal(model.TaskMessage{Version: 1, TaskID: taskID})
	if err != nil {
		return false, err
	}
	if err := publish(ctx, kind, strconv.FormatInt(eventID, 10), body); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE review_outbox SET published_at=clock_timestamp() WHERE id=$1`, eventID)
	if err != nil {
		return false, database.SafeError("mark published", err)
	}
	if err := tx.Commit(); err != nil {
		return false, database.SafeError("commit dispatch", err)
	}
	return true, nil // 只表示 broker 接收确认，不代表 Worker 执行成功。
}
