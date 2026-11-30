package worker

import (
	"context"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// DeliveryHandler 抽象单条消息处理逻辑，便于 Worker Pool 独立于 RabbitMQ 做并发单元测试。
type DeliveryHandler func(ctx context.Context, delivery amqp.Delivery) error

// PoolConfig 描述 Worker 进程内并发池与优雅停机排空参数。
type PoolConfig struct {
	Concurrency   int           // 并发 worker goroutine 数量（通常与 RabbitMQ prefetch 一致）。
	DrainTimeout  time.Duration // 收到退出信号后，等待在途任务完成的最大宽限时间。
	CancelConsume func()        // 停止从 broker 接收新消息的回调（通常调用 client.Cancel）。
	Logger        *log.Logger
}

// RunPool 启动固定数量的 worker goroutine 并发消费 deliveries 通道，并在收到 ctx 取消信号时执行优雅排空（Graceful Drain）：
//  1. 先调用 CancelConsume 停止拉取新消息，并标记 stopping；
//  2. 给正在执行中的任务保留独立 execCtx，在 DrainTimeout 内等待它们完成并 Ack；
//  3. 若超时仍有任务未结束，再强制取消 execCtx 并等待全部 goroutine 干净退出；
//  4. 单个 worker 发生 panic 或基础设施错误时，安全回收所有并发协程并返回错误，交由外层重建 AMQP 连接。
func RunPool(ctx context.Context, deliveries <-chan amqp.Delivery, cfg PoolConfig, handle DeliveryHandler) error {
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = 30 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()

	var (
		stopping   atomic.Bool
		cancelOnce sync.Once
		errOnce    sync.Once
		fatalErr   error
		wg         sync.WaitGroup
		allDone    = make(chan struct{})
		stopIdle   = make(chan struct{})
	)
	stopConsume := func() {
		stopping.Store(true)
		cancelOnce.Do(func() {
			close(stopIdle)
			if cfg.CancelConsume != nil {
				cfg.CancelConsume()
			}
		})
	}
	recordFatal := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			fatalErr = err
		})
		stopConsume()
		cancelExec()
	}

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				if stopping.Load() {
					return
				}
				var (
					delivery amqp.Delivery
					open     bool
				)
				select {
				case <-execCtx.Done():
					return
				case <-stopIdle:
					return
				case delivery, open = <-deliveries:
					if !open {
						return
					}
				}
				if stopping.Load() {
					// 停机排空期间如果缓冲区还有尚未开始处理的消息，直接安全退出，外层关闭连接后由 broker 重新投递。
					return
				}
				if err := runWithRecover(execCtx, delivery, handle, logger, workerID); err != nil {
					recordFatal(err)
					return
				}
			}
		}(i + 1)
	}

	go func() {
		wg.Wait()
		close(allDone)
	}()

	select {
	case <-allDone:
		if fatalErr != nil {
			return fatalErr
		}
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("RabbitMQ delivery stream closed")
	case <-ctx.Done():
		logger.Printf("shutdown signal received; draining active workers (timeout=%s)", drainTimeout)
		stopConsume()
		timer := time.NewTimer(drainTimeout)
		defer timer.Stop()
		select {
		case <-allDone:
			logger.Print("all active workers drained cleanly")
			return nil
		case <-timer.C:
			logger.Print("worker drain timeout reached; forcing cancellation of remaining tasks")
			cancelExec()
			<-allDone
			return nil
		}
	}
}

func runWithRecover(ctx context.Context, delivery amqp.Delivery, handle DeliveryHandler, logger *log.Logger, workerID int) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Printf("worker=%d panic recovered: %v\n%s", workerID, rec, debug.Stack())
			err = fmt.Errorf("worker panic recovered")
		}
	}()
	return handle(ctx, delivery)
}
