package repository

import (
	"context"       // 保存快照也受仓库超时约束。
	"encoding/json" // 结构体序列化为 JSONB。

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

// SaveChanges 在模型调用前留下完整输入证据；已结束任务不能被后来执行覆盖。
func (p *PostgresRepository) SaveChanges(ctx context.Context, id string, changes model.ChangeSet) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel() // 正常结束也回收计时器。
	data, err := json.Marshal(changes)
	if err != nil {
		return database.SafeError("encode changes", err)
	}
	result, err := p.db.ExecContext(ctx, `UPDATE review_tasks SET changes=$2::jsonb, updated_at=clock_timestamp()
		WHERE id=$1 AND status='running' AND github_source IS NOT NULL AND changes IS NULL AND (($3=0 AND attempts=0 AND lease_until IS NULL) OR ($3>0 AND attempts=$3 AND lease_until>clock_timestamp()))`, id, string(data), p.attempt)
	return changedOne(result, err) // 零行意味着状态或来源不符；不悄悄当成功。
}
