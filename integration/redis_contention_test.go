package integration_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"ai-code-reviewer/internal/idempotency"
)

func TestRedisConcurrentContendersHaveOneOwner(t *testing.T) {
	client, prefix := redisFixture(t) // 未配置真实 Redis 时明确跳过，不用替身冒充通过。
	gate := idempotency.NewRedisGate(client, prefix, 30*time.Second, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const contenders = 32
	type outcome struct {
		owner    string
		acquired bool
		err      error
	}
	start := make(chan struct{})
	results := make(chan outcome, contenders)
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 关闭通道会同时放行所有竞争者，无须用 Sleep 猜时序。
			owner := fmt.Sprintf("request-%d", i)
			ok, err := gate.Acquire(ctx, "contended-delivery", owner)
			results <- outcome{owner: owner, acquired: ok, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	var winner string
	winners := 0
	for result := range results {
		if result.err != nil {
			t.Errorf("contender %s failed: %v", result.owner, result.err)
		}
		if result.acquired {
			winner = result.owner
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("winners=%d, want exactly one before any release", winners)
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	// TTL 大于整个测试预算；所有请求完成前不释放，避免把顺序拿锁当成并发互斥。
	if ok, err := gate.Acquire(ctx, "independent-delivery", "independent"); err != nil || !ok {
		t.Fatalf("unrelated delivery should not be blocked: %t %v", ok, err)
	}
	if err := gate.Release(ctx, "contended-delivery", winner); err != nil {
		t.Fatal(err)
	}
	if ok, err := gate.Acquire(ctx, "contended-delivery", "next-owner"); err != nil || !ok {
		t.Fatalf("after winner releases, a new request should acquire: %t %v", ok, err)
	}
	// redisFixture 的 Cleanup 只删除这个测试的随机前缀。
}
