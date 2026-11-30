package worker_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/worker"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestRunPoolBoundedConcurrency(t *testing.T) {
	deliveries := make(chan amqp.Delivery, 8)
	for i := 0; i < 8; i++ {
		deliveries <- amqp.Delivery{Body: []byte(`{"version":1,"task_id":"t"}`)}
	}
	close(deliveries)

	var active, maxActive, completed atomic.Int32
	err := worker.RunPool(context.Background(), deliveries, worker.PoolConfig{
		Concurrency:  3,
		DrainTimeout: time.Second,
	}, func(ctx context.Context, _ amqp.Delivery) error {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		active.Add(-1)
		completed.Add(1)
		return nil
	})
	if err == nil || completed.Load() != 8 {
		// 正常关闭通道返回 "RabbitMQ delivery stream closed"，但全部 8 条都应执行完。
		t.Fatalf("completed=%d err=%v", completed.Load(), err)
	}
	if maxActive.Load() < 2 || maxActive.Load() > 3 {
		t.Fatalf("expected bounded concurrency in [2,3], got maxActive=%d", maxActive.Load())
	}
}

func TestRunPoolGracefulDrainWaitsForInFlightTask(t *testing.T) {
	deliveries := make(chan amqp.Delivery, 2)
	deliveries <- amqp.Delivery{Body: []byte("job-1")}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var canceledConsume atomic.Bool
	var finishedCleanly atomic.Bool

	done := make(chan error, 1)
	go func() {
		done <- worker.RunPool(ctx, deliveries, worker.PoolConfig{
			Concurrency:  2,
			DrainTimeout: time.Second,
			CancelConsume: func() {
				canceledConsume.Store(true)
				close(deliveries)
			},
		}, func(execCtx context.Context, _ amqp.Delivery) error {
			close(started)
			select {
			case <-time.After(80 * time.Millisecond):
				if execCtx.Err() == nil {
					finishedCleanly.Store(true)
				}
				return nil
			case <-execCtx.Done():
				return execCtx.Err()
			}
		})
	}()

	<-started
	cancel() // 发出停机信号，任务仍应在 DrainTimeout 内正常跑完而不被强杀。

	if err := <-done; err != nil {
		t.Fatalf("expected nil on graceful shutdown, got %v", err)
	}
	if !canceledConsume.Load() || !finishedCleanly.Load() {
		t.Fatalf("canceledConsume=%v finishedCleanly=%v", canceledConsume.Load(), finishedCleanly.Load())
	}
}

func TestRunPoolRecoversWorkerPanic(t *testing.T) {
	deliveries := make(chan amqp.Delivery, 1)
	deliveries <- amqp.Delivery{Body: []byte("boom")}

	err := worker.RunPool(context.Background(), deliveries, worker.PoolConfig{
		Concurrency:  2,
		DrainTimeout: time.Second,
	}, func(context.Context, amqp.Delivery) error {
		panic("unexpected worker crash")
	})
	if err == nil {
		t.Fatal("expected error from recovered worker panic")
	}
}

func TestLeaseHeartbeatRenewsAndCancelsOnConflict(t *testing.T) {
	t.Run("renews_and_stops_cleanly", func(t *testing.T) {
		var ticks atomic.Int32
		stop := worker.StartLeaseHeartbeat(
			context.Background(),
			15*time.Millisecond,
			time.Second,
			func(context.Context) error {
				ticks.Add(1)
				return nil
			},
			func() { t.Error("unexpected lease lost callback") },
			nil,
			"task-1",
		)
		time.Sleep(60 * time.Millisecond)
		stop()
		afterStop := ticks.Load()
		if afterStop < 2 {
			t.Fatalf("expected >=2 lease renewals, got %d", afterStop)
		}
		time.Sleep(40 * time.Millisecond)
		if ticks.Load() != afterStop {
			t.Fatalf("heartbeat kept ticking after stop: before=%d after=%d", afterStop, ticks.Load())
		}
	})

	t.Run("cancels_task_when_lease_lost", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var lost atomic.Bool
		stop := worker.StartLeaseHeartbeat(
			ctx,
			15*time.Millisecond,
			time.Second,
			func(context.Context) error {
				return model.ErrStateConflict
			},
			func() {
				lost.Store(true)
				cancel()
			},
			nil,
			"task-2",
		)
		defer stop()

		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("expected task context to be canceled on ErrStateConflict")
		}
		if !lost.Load() || !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("lost=%v err=%v", lost.Load(), ctx.Err())
		}
	})
}

func TestRunPoolIdleWorkersExitImmediatelyWhenCancelDoesNotCloseChannel(t *testing.T) {
	deliveries := make(chan amqp.Delivery) // 模拟网络断联：CancelConsume 无法关闭 deliveries 通道。
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- worker.RunPool(ctx, deliveries, worker.PoolConfig{
			Concurrency:   4,
			DrainTimeout:  5 * time.Second,
			CancelConsume: func() {}, // 模拟 Broker 不可达，未关闭 deliveries。
		}, func(context.Context, amqp.Delivery) error {
			return nil
		})
	}()

	time.Sleep(20 * time.Millisecond) // 让 4 个空闲 worker 进入 select 等待态。
	started := time.Now()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil on shutdown, got %v", err)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("idle workers waited too long during shutdown: %s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("idle workers hung until DrainTimeout when deliveries stayed open")
	}
}
