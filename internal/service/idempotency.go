package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"ai-code-reviewer/internal/model"
)

// DeliveryRepository 扩展而不扩大原来的 Repository：Worker 不需要知道入口幂等。
type DeliveryRepository interface {
	Repository
	SubmitDelivery(context.Context, model.Review, string) (model.Review, error)
	FindDelivery(context.Context, string, string) (model.Review, error)
}

// DeliveryGate 隔离具体 Redis 客户端，单元测试可精确模拟超时和锁竞争。
type DeliveryGate interface {
	Acquire(ctx context.Context, delivery, owner string) (bool, error)
	Release(ctx context.Context, delivery, owner string) error
}

type Idempotent struct {
	*Async     // 嵌入：直接复用 GetByID、List、Ready；只替换 Create。
	repository DeliveryRepository
	gate       DeliveryGate
	logger     *log.Logger
}

func NewIdempotent(repo DeliveryRepository, gate DeliveryGate, logger *log.Logger) *Idempotent {
	return &Idempotent{Async: NewAsync(repo), repository: repo, gate: gate, logger: logger}
}

func (s *Idempotent) Create(ctx context.Context, input model.ReviewInput) (model.Review, error) {
	if input.Source == nil {
		return s.Async.Create(ctx, input)
	} // 手动代码提交没有 Delivery ID，不去重。
	task, err := prepareTask(ctx, input)
	if err != nil {
		return model.Review{}, err
	} // 无效输入不占 Redis 键。
	// 用审查所需的规范化 Source 指纹，而非整个 payload：无关字段/JSON 空格不影响语义。
	// 结构体 JSON 的字段顺序固定。base/head、事件、PR 编号等改变时，同 ID 返回冲突。
	raw, err := json.Marshal(task.Source)
	if err != nil {
		return model.Review{}, err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(raw))
	delivery, owner := task.Source.DeliveryID, task.ID // 随机 task ID 同时作为本次锁的 owner。
	acquired, lockErr := s.gate.Acquire(ctx, delivery, owner)
	if lockErr != nil {
		// Redis 是优化层，PostgreSQL 的唯一键+事务仍能保证不重复建任务。
		// 错误时绝不能把请求当作 duplicate 丢弃，也不打印含凭证的原始连接错误。
		s.logger.Print("redis gate unavailable; falling back to PostgreSQL idempotency")
	} else if !acquired {
		previous, err := s.repository.FindDelivery(ctx, delivery, fingerprint)
		if errors.Is(err, model.ErrNotFound) {
			// 别人持锁不代表任务已提交；不能返回成功让发送方误以为已可靠接收。
			return model.Review{}, model.ErrDeliveryInProgress
		}
		return previous, err
	} else {
		defer func() {
			// 客户端断开也尝试清锁，但最多 1s；崩溃来不及执行 defer 时由 TTL 兜底。
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			if err := s.gate.Release(cleanup, delivery, owner); err != nil {
				s.logger.Print("redis gate release unconfirmed; waiting for lock TTL")
			}
		}()
	}
	return s.repository.SubmitDelivery(ctx, task, fingerprint)
}
