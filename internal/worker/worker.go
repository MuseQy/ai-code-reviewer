// Package worker 负责“消息 → 领取 → 复用审查业务 → 确认”，不解析 HTTP 请求。
package worker

import (
	"context"
	"errors"
	"io"
	"log"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/service"
	amqp "github.com/rabbitmq/amqp091-go"
)

// PRCommenter 是可选的审查报告回写接口（例如回写到 GitHub PR Review Comments）。
type PRCommenter interface {
	PostPRReview(ctx context.Context, source model.GitHubSource, result model.ReviewResult) error
}

// TaskPRCommenter 是可选扩展接口：回写前核对 PR 最新 head SHA 并使用任务标记防重。
type TaskPRCommenter interface {
	PostPRReviewForTask(ctx context.Context, taskID string, source model.GitHubSource, result model.ReviewResult) error
}

type Worker struct {
	Repo                                *repository.PostgresRepository // Claim 返回携带 attempt 的仓库，限制旧执行写回。
	Reviewer                            service.Reviewer               // 审查器接口（可注入单模型或分级路由 Runner）。
	Changes                             service.ChangeSource           // 沿用固定 SHA GitHub 客户端。
	Commenter                           PRCommenter                    // 可选：任务完成后将报告回写到 GitHub PR。
	TaskTimeout, Lease, FinalizeTimeout time.Duration
	HeartbeatInterval                   time.Duration // 可选：租约续期心跳间隔；<=0 时默认取 Lease/3。
	Logger                              *log.Logger
}

func (w *Worker) logger() *log.Logger {
	if w.Logger == nil {
		return log.New(io.Discard, "", 0)
	}
	return w.Logger
}

func (w *Worker) heartbeatInterval() time.Duration {
	if w.HeartbeatInterval > 0 {
		return w.HeartbeatInterval
	}
	if w.Lease <= 0 {
		return 0
	}
	interval := w.Lease / 3
	if interval < time.Second {
		interval = time.Second
	}
	return interval
}

// StartLeaseHeartbeat 启动一个受控的租约自动续期协程。
// 当 renew 返回 ErrStateConflict（租约丢失/被其他 Worker 接管）时立即调用 onLeaseLost 取消当前任务，防止重复调用 LLM 计费。
// 调用返回的 stop 函数会同步等待心跳协程退出，杜绝 goroutine 泄露。
func StartLeaseHeartbeat(
	parent context.Context,
	interval time.Duration,
	renewTimeout time.Duration,
	renew func(context.Context) error,
	onLeaseLost func(),
	logger *log.Logger,
	taskID string,
) func() {
	if interval <= 0 || renew == nil {
		return func() {}
	}
	if renewTimeout <= 0 {
		renewTimeout = 5 * time.Second
	}
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-parent.Done():
				return
			case <-ticker.C:
				hbCtx, cancel := context.WithTimeout(parent, renewTimeout)
				err := renew(hbCtx)
				cancel()
				if err == nil {
					continue
				}
				if errors.Is(err, model.ErrStateConflict) {
					logger.Printf("task=%s lease lost during execution; canceling task", taskID)
					if onLeaseLost != nil {
						onLeaseLost()
					}
					return
				}
				if parent.Err() != nil {
					return
				}
				logger.Printf("task=%s lease renew failed: %v", taskID, err)
			}
		}
	}()
	return func() {
		close(stopCh)
		<-doneCh
	}
}

// Handle 一次处理一条 delivery。基础设施失败返回 error，外层关闭连接，未确认消息重投。
func (w *Worker) Handle(ctx context.Context, delivery amqp.Delivery) error {
	logger := w.logger()
	message, err := model.ParseTaskMessage(delivery.Body)
	if err != nil {
		logger.Print("invalid message -> dead-letter queue")
		return delivery.Nack(false, false) // 不重回工作队列；broker 用 DLX 转交 DLQ。
	}
	if _, err := w.Repo.GetByID(ctx, message.TaskID); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return delivery.Nack(false, false)
		} // 错误生产者引用不存在的任务。
		return err // DB 暂不可用不能当成坏消息丢弃。
	}
	attemptRepo, err := w.Repo.Claim(ctx, message.TaskID, w.Lease)
	if errors.Is(err, model.ErrStateConflict) {
		// completed/failed 已有终态；pending 重试已有 Outbox；running 由租约恢复器兜底。
		// 因此冗余通知可 Ack，不需要持续 Nack 造成忙循环。
		return delivery.Ack(false)
	}
	if err != nil {
		return err
	}
	logger.Printf("task=%s started", message.TaskID)
	executionCtx, cancel := context.WithTimeout(ctx, w.TaskTimeout)
	stopHeartbeat := StartLeaseHeartbeat(
		executionCtx,
		w.heartbeatInterval(),
		w.FinalizeTimeout,
		func(hbCtx context.Context) error {
			return attemptRepo.RenewLease(hbCtx, message.TaskID, w.Lease)
		},
		cancel,
		logger,
		message.TaskID,
	)
	svc := service.NewWithChanges(attemptRepo, w.Reviewer, w.FinalizeTimeout, w.Changes)
	_, processErr := svc.Process(executionCtx, message.TaskID) // Process 内部先保存 Diff，再调用模型，最后落库。
	stopHeartbeat()                                            // 确保心跳协程退出后再收尾检查。
	cancel()                                                   // 释放执行定时器；后续检查有自己的有限预算。
	checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), w.FinalizeTimeout)
	defer cancelCheck()
	task, err := w.Repo.GetByID(checkCtx, message.TaskID)
	if err != nil {
		return err
	} // 未确认保存结果时，不能 Ack。
	if task.Status == model.StatusRunning { // 例如终态事务失败：保留原消息，等待恢复器。
		if processErr != nil {
			return processErr
		}
		return model.ErrStateConflict
	}
	if task.Status == model.StatusCompleted && w.Commenter != nil && task.Source != nil && task.Result != nil &&
		task.Source.Event == "pull_request" && task.Source.PRNumber > 0 {
		commentTimeout := 10 * time.Second
		if w.FinalizeTimeout > commentTimeout {
			commentTimeout = w.FinalizeTimeout
		}
		commentCtx, cancelComment := context.WithTimeout(context.WithoutCancel(ctx), commentTimeout)
		post := func(postCtx context.Context, t model.Review) error {
			if aware, ok := w.Commenter.(TaskPRCommenter); ok {
				return aware.PostPRReviewForTask(postCtx, t.ID, *t.Source, *t.Result)
			}
			return w.Commenter.PostPRReview(postCtx, *t.Source, *t.Result)
		}
		if task.WritebackStatus == "pending" && w.Repo != nil {
			if _, wbErr := w.Repo.DeliverWriteback(commentCtx, task.ID, commentTimeout+5*time.Second, post); wbErr != nil {
				logger.Printf("task=%s pr=%d github comment write-back tracking error: %v", task.ID, task.Source.PRNumber, wbErr)
			}
			if refreshed, getErr := w.Repo.GetByID(commentCtx, task.ID); getErr == nil {
				task = refreshed
				logger.Printf("task=%s pr=%d writeback_status=%s writeback_attempts=%d writeback_error=%s",
					task.ID, task.Source.PRNumber, task.WritebackStatus, task.WritebackAttempts, task.WritebackError)
			}
		} else {
			if commentErr := post(commentCtx, task); commentErr != nil {
				logger.Printf("task=%s pr=%d github comment write-back failed: %v", task.ID, task.Source.PRNumber, commentErr)
			} else {
				logger.Printf("task=%s pr=%d github comment posted", task.ID, task.Source.PRNumber)
			}
		}
		cancelComment()
	}
	logger.Printf("task=%s status=%s attempts=%d last_error=%s", task.ID, task.Status, task.Attempts, task.LastErrorCode)
	return delivery.Ack(false) // 仅确认这一条，multiple=false，避免误确认别的任务。
}
