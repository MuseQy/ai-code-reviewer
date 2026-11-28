package service

import (
	"ai-code-reviewer/internal/model"
	"context" // 入站请求只控制提交，不控制未来 Worker 的生命周期。
)

// Async 通过嵌入复用查询、输入校验和 Submit，只替换 Create 用例的行为。
// Idempotent 组合此类型，为 Webhook 入口增加幂等去重，手动入口继续复用 Async。
type Async struct{ *Service }

func NewAsync(repo Repository) *Async {
	return &Async{Service: New(repo, nil, 0)} // API 不需要 Reviewer，也不能发起收费模型调用。
}

// Create 的成功表示 task+outbox 已持久化；不表示消息已入 RabbitMQ 或审查已结束。
func (s *Async) Create(ctx context.Context, input model.ReviewInput) (model.Review, error) {
	return s.Submit(ctx, input) // Repository.CreateTask 在一个事务内写两张表。
}
