package config

import (
	"fmt"
	"regexp"
	"time"

	"github.com/redis/go-redis/v9"
)

type Redis struct {
	Options *redis.Options // 含密码，不能打印整体配置。
	Prefix  string
	LockTTL time.Duration
	Timeout time.Duration
}

func LoadRedis() (Redis, error) {
	var cfg Redis
	var err error
	cfg.Options, err = redis.ParseURL(envOr("REDIS_URL", "redis://127.0.0.1:6382/0"))
	if err != nil {
		return cfg, fmt.Errorf("REDIS_URL 必须是有效的 redis:// 或 rediss:// URL")
	}
	cfg.Prefix = envOr("REDIS_PREFIX", "ai-code-reviewer.review")
	if !regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,80}$`).MatchString(cfg.Prefix) {
		return cfg, fmt.Errorf("REDIS_PREFIX 只能包含 1..80 个字母数字或 _.-")
	}
	cfg.Timeout, err = durationEnv("REDIS_TIMEOUT", "300ms")
	if err != nil {
		return cfg, err
	}
	if cfg.Timeout > time.Second {
		return cfg, fmt.Errorf("REDIS_TIMEOUT 不能大于 1s；给数据库提交留下预算")
	}
	cfg.LockTTL, err = durationEnv("IDEMPOTENCY_LOCK_TTL", "15s")
	if err != nil {
		return cfg, err
	}
	if cfg.LockTTL < 10*time.Second {
		return cfg, fmt.Errorf("IDEMPOTENCY_LOCK_TTL 至少 10s，覆盖 API 的 5s 提交预算")
	}
	cfg.Options.DialTimeout = cfg.Timeout
	cfg.Options.ReadTimeout = cfg.Timeout
	cfg.Options.WriteTimeout = cfg.Timeout
	cfg.Options.PoolTimeout = cfg.Timeout
	cfg.Options.ContextTimeoutEnabled = true // 命令 I/O 尊重更短的请求 context。
	cfg.Options.MaxRetries = -1              // 超时后 SET 是否成功未知；不在客户端偷偷重试抢锁。
	return cfg, nil
}
