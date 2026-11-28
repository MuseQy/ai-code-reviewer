package config_test // 通过环境变量测试启动配置；每个测试结束后自动还原环境。

import (
	"testing" // t.Setenv 会登记清理操作，因此这些测试不要 t.Parallel。
	"time"    // 比较解析后的时长。

	"ai-code-reviewer/internal/config"
)

// cleanEnv 防止开发者真实环境里的 Key、模型和超时影响测试。
func cleanEnv(t *testing.T) {
	t.Helper() // 如果辅助函数失败，让测试报告定位到调用处。
	for _, key := range []string{"DATABASE_URL", "DB_MAX_OPEN_CONNS", "DB_MAX_IDLE_CONNS", "DB_CONN_MAX_LIFETIME", "DB_TIMEOUT", "HTTP_ADDR", "REVIEW_MODE", "REQUEST_TIMEOUT", "LLM_TIMEOUT", "LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL", "LLM_MAX_OUTPUT_TOKENS", "LLM_TOKEN_LIMIT_FIELD", "LLM_RESPONSE_FORMAT"} {
		t.Setenv(key, "") // 测试结束后 testing 会恢复原值。
	}
}

// TestDefaultsAndOverrides 验证无 Key 可运行离线模式，同时允许覆盖地址、时长和协议选项。
func TestDefaultsAndOverrides(t *testing.T) {
	cleanEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReviewMode != "demo" || cfg.HTTPAddr != "127.0.0.1:8091" || cfg.LLMTimeout != 45*time.Second || cfg.LLMAPIKey != "" {
		t.Fatal("unexpected default configuration")
	}
	t.Setenv("REVIEW_MODE", "openai-compatible")
	// Worker 的模型预算与 HTTP 接收预算已经解耦。
	t.Setenv("LLM_TIMEOUT", "90s")
	t.Setenv("LLM_MAX_OUTPUT_TOKENS", "4096")
	t.Setenv("LLM_TOKEN_LIMIT_FIELD", "max_tokens")
	cfg, err = config.Load()
	if err != nil || cfg.LLMTimeout != 90*time.Second || cfg.MaxOutputTokens != 4096 || cfg.TokenLimitField != "max_tokens" {
		t.Fatalf("configuration overrides failed: %v", err)
	}
}

// TestBadConfiguration 检查易错的单位、负数以及超时关系。
func TestBadConfiguration(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"unknown_mode", "REVIEW_MODE", "real"},
		{"no_duration_unit", "LLM_TIMEOUT", "45"},
		{"negative_duration", "LLM_TIMEOUT", "-1s"},
		{"too_large_duration", "LLM_TIMEOUT", "100h"},
		{"non_integer_tokens", "LLM_MAX_OUTPUT_TOKENS", "abc"},
		{"zero_tokens", "LLM_MAX_OUTPUT_TOKENS", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(tc.key, tc.value)
			if _, err := config.Load(); err == nil {
				t.Fatal("invalid environment accepted")
			}
		})
	}
}

// 数据库参数在启动阶段拒绝错误值，避免第一次请求才发现池配置无效。
func TestDatabaseConfiguration(t *testing.T) {
	for _, item := range []struct{ key, value string }{
		{"DB_MAX_OPEN_CONNS", "0"}, {"DB_MAX_OPEN_CONNS", "101"}, {"DB_MAX_IDLE_CONNS", "11"},
		{"DB_MAX_IDLE_CONNS", "-1"}, {"DB_TIMEOUT", "0s"}, {"DB_CONN_MAX_LIFETIME", "bad"},
	} {
		t.Run(item.key+item.value, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(item.key, item.value)
			if _, err := config.LoadDatabase(); err == nil {
				t.Fatal("bad DB config accepted")
			}
		})
	}
}
