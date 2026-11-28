package config_test

import (
	"ai-code-reviewer/internal/config"
	"testing"
)

func TestRedisConfig(t *testing.T) {
	for _, key := range []string{"REDIS_URL", "REDIS_PREFIX", "REDIS_TIMEOUT", "IDEMPOTENCY_LOCK_TTL"} {
		t.Setenv(key, "")
	}
	cfg, err := config.LoadRedis()
	if err != nil || cfg.Options.MaxRetries != -1 || !cfg.Options.ContextTimeoutEnabled {
		t.Fatalf("configuration: %v", err)
	}
	for _, tc := range []struct{ key, value string }{
		{"REDIS_URL", "http://example.com"}, {"REDIS_PREFIX", "bad prefix"}, {"REDIS_TIMEOUT", "2s"}, {"REDIS_TIMEOUT", "0s"}, {"IDEMPOTENCY_LOCK_TTL", "1s"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := config.LoadRedis(); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}
