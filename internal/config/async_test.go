package config

import (
	"testing" // 配置错误必须在接收任务之前发现。
	"time"
)

func TestAsyncLeaseBudget(t *testing.T) {
	for _, name := range []string{"RABBITMQ_URL", "QUEUE_PREFIX", "TASK_TIMEOUT", "TASK_LEASE", "DEMO_DELAY", "WORKER_CONCURRENCY", "CHUNK_CONCURRENCY", "WORKER_DRAIN_TIMEOUT"} {
		t.Setenv(name, "")
	}
	cfg, err := LoadAsync(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerConcurrency != 4 || cfg.ChunkConcurrency != 3 || cfg.ShutdownDrainTimeout != 30*time.Second {
		t.Fatalf("unexpected concurrency defaults: %+v", cfg)
	}
	t.Setenv("TASK_LEASE", "185s") // 等于预算也没有安全余量，必须拒绝。
	if _, err := LoadAsync(5 * time.Second); err == nil {
		t.Fatal("unsafe lease accepted")
	}
	t.Setenv("TASK_LEASE", "210s")
	t.Setenv("DEMO_DELAY", "0s")
	if _, err := LoadAsync(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ key, val string }{
		{"WORKER_CONCURRENCY", "0"},
		{"WORKER_CONCURRENCY", "33"},
		{"CHUNK_CONCURRENCY", "0"},
		{"CHUNK_CONCURRENCY", "9"},
		{"WORKER_DRAIN_TIMEOUT", "0s"},
	} {
		t.Run(bad.key+"="+bad.val, func(t *testing.T) {
			t.Setenv(bad.key, bad.val)
			if _, err := LoadAsync(5 * time.Second); err == nil {
				t.Fatalf("accepted invalid %s=%s", bad.key, bad.val)
			}
		})
	}
}
