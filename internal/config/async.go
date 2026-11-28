package config

import (
	"fmt"     // 在开始处理之前拒绝不合理的预算。
	"regexp"  // 队列前缀限制为安全、可辨认的字符。
	"strconv" // 解析并发度配置。
	"time"    // Worker 生命周期预算。
)

type Async struct {
	URL                  string        // AMQP 连接串可能包含密码，不能整体打印配置。
	Prefix               string        // RabbitMQ 交换机与队列命名空间前缀。
	TaskTimeout          time.Duration // 一次 GitHub+模型执行的最长时间。
	Lease                time.Duration // 数据库执行租约；必须覆盖执行和收尾预算。
	DemoDelay            time.Duration // 人为慢审查，仅对 demo/demo-failure 生效。
	WorkerConcurrency    int           // 单 Worker 进程内并发消费的任务数（RabbitMQ prefetch 与 Worker Pool 大小）。
	ChunkConcurrency     int           // 单任务内多 Chunk 并发调用 LLM 的最大并发度。
	ShutdownDrainTimeout time.Duration // 停机时等待在途任务优雅收尾的最长时间。
}

func LoadAsync(dbTimeout time.Duration) (Async, error) {
	cfg := Async{URL: envOr("RABBITMQ_URL", "amqp://review:review_dev_password@127.0.0.1:5676/"), Prefix: envOr("QUEUE_PREFIX", "ai-code-reviewer.review")}
	if !regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,80}$`).MatchString(cfg.Prefix) {
		return cfg, fmt.Errorf("QUEUE_PREFIX 只能包含 1..80 个字母数字或 _.-")
	}
	var err error
	cfg.TaskTimeout, err = durationEnv("TASK_TIMEOUT", "180s")
	if err != nil {
		return cfg, err
	}
	cfg.Lease, err = durationEnv("TASK_LEASE", "210s")
	if err != nil {
		return cfg, err
	}
	if cfg.Lease <= cfg.TaskTimeout+dbTimeout+5*time.Second {
		return cfg, fmt.Errorf("TASK_LEASE 必须大于 TASK_TIMEOUT + DB_TIMEOUT + 5s")
	}
	cfg.DemoDelay, err = time.ParseDuration(envOr("DEMO_DELAY", "3s")) // 允许 0s，方便测试和快速演示。
	if err != nil || cfg.DemoDelay < 0 || cfg.DemoDelay >= cfg.TaskTimeout {
		return cfg, fmt.Errorf("DEMO_DELAY 必须 >=0 且小于 TASK_TIMEOUT")
	}
	cfg.WorkerConcurrency, err = strconv.Atoi(envOr("WORKER_CONCURRENCY", "4"))
	if err != nil || cfg.WorkerConcurrency < 1 || cfg.WorkerConcurrency > 32 {
		return cfg, fmt.Errorf("WORKER_CONCURRENCY 必须为 1..32 的整数")
	}
	cfg.ChunkConcurrency, err = strconv.Atoi(envOr("CHUNK_CONCURRENCY", "3"))
	if err != nil || cfg.ChunkConcurrency < 1 || cfg.ChunkConcurrency > 8 {
		return cfg, fmt.Errorf("CHUNK_CONCURRENCY 必须为 1..8 的整数")
	}
	cfg.ShutdownDrainTimeout, err = durationEnv("WORKER_DRAIN_TIMEOUT", "30s")
	if err != nil {
		return cfg, err
	}
	return cfg, nil
}
