package config

import (
	"fmt"     // 启动配置错误必须在开始监听前发现。
	"os"      // 密钥保留原始值；不能 TrimSpace 后与 GitHub 中配置的值不一致。
	"strconv" // 解析布尔开关。
	"strings" // 将逗号分隔的白名单转换为切片。
	"time"    // 时间预算类型。

	"ai-code-reviewer/internal/model"
)

type GitHub struct {
	Secret       string        // Webhook 共享密钥，必填，不提供默认公开密钥。
	APIURL       string        // 默认连接本地假 GitHub；真实来源通过 GITHUB_API_URL 显式指定。
	Token        string        // GitHub 读取凭证，与 Webhook Secret、LLM Key 都不同。
	AllowedRepos []string      // 只接受显式配置的仓库，防止误用其他仓库事件。
	Timeout      time.Duration // 单次 GitHub HTTP 调用预算。
	Addr         string        // 专用 Webhook 监听地址；不开放历史/源码查询接口。
	PostReview   bool          // 是否将完成的 PR 审查报告回写为 GitHub PR Review Comments。
}

// LoadGitHub 与 LoadDatabase 分开，所以建表不需要先准备 GitHub 凭证。
func LoadGitHub() (GitHub, error) {
	cfg, err := LoadGitHubClient() // 共享出站配置解析，但入站验签要求仅在这里检查。
	if err != nil {
		return GitHub{}, err
	}
	cfg.Secret, cfg.Addr = os.Getenv("GITHUB_WEBHOOK_SECRET"), envOr("WEBHOOK_ADDR", "127.0.0.1:8092")
	if len(cfg.Secret) < 16 {
		return GitHub{}, fmt.Errorf("GITHUB_WEBHOOK_SECRET 至少 16 字节；请在 GitHub 和服务端设置同一随机密钥")
	}
	for _, repo := range strings.Split(os.Getenv("GITHUB_ALLOWED_REPOS"), ",") {
		repo = strings.TrimSpace(repo)
		if !model.ValidRepo(repo) {
			return GitHub{}, fmt.Errorf("GITHUB_ALLOWED_REPOS 必填，格式为 owner/repo，多个用逗号分隔")
		}
		cfg.AllowedRepos = append(cfg.AllowedRepos, repo)
	}
	return cfg, nil
}

// LoadGitHubClient 只给 Worker 读取出站 API 配置；Worker 不接收 Webhook，不需要共享签名密钥。
func LoadGitHubClient() (GitHub, error) {
	cfg := GitHub{APIURL: envOr("GITHUB_API_URL", "http://127.0.0.1:8097"), Token: strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))}
	var err error
	cfg.Timeout, err = durationEnv("GITHUB_TIMEOUT", "5s")
	if err != nil {
		return cfg, err
	}
	cfg.PostReview, err = strconv.ParseBool(envOr("GITHUB_POST_REVIEW_ENABLED", "false"))
	if err != nil {
		return cfg, fmt.Errorf("GITHUB_POST_REVIEW_ENABLED 必须为 true/false")
	}
	return cfg, nil
}
