package config_test

import (
	"ai-code-reviewer/internal/config"
	"testing"
	"time"
)

func TestGitHubConfiguration(t *testing.T) {
	for _, key := range []string{"GITHUB_WEBHOOK_SECRET", "GITHUB_ALLOWED_REPOS", "GITHUB_API_URL", "GITHUB_TOKEN", "GITHUB_TIMEOUT", "WEBHOOK_TIMEOUT", "WEBHOOK_ADDR"} {
		t.Setenv(key, "")
	}
	if _, err := config.LoadGitHub(); err == nil {
		t.Fatal("missing secret accepted")
	}
	t.Setenv("GITHUB_WEBHOOK_SECRET", "long-test-secret-with-space ")
	if _, err := config.LoadGitHub(); err == nil {
		t.Fatal("missing repository allowlist accepted")
	}
	t.Setenv("GITHUB_ALLOWED_REPOS", "acme/demo, another/project")
	cfg, err := config.LoadGitHub()
	if err != nil || cfg.Secret != "long-test-secret-with-space " || len(cfg.AllowedRepos) != 2 || cfg.Timeout != 5*time.Second {
		t.Fatalf("cfg defaults invalid, err=%v", err)
	}
	t.Setenv("GITHUB_TIMEOUT", "8s")
	if _, err := config.LoadGitHub(); err != nil {
		t.Fatal("异步模式下 GitHub 超时不应受 Webhook 接收预算限制")
	}
}
