package testutil // 仅给测试用；运行服务仍然必须连接真实 PostgreSQL。

import (
	"ai-code-reviewer/internal/model"
	"context"
)

func (m *Repository) SaveChanges(ctx context.Context, id string, changes model.ChangeSet) error {
	return m.change(ctx, id, model.StatusRunning, func(task *model.Review) { task.Changes = &changes })
}
