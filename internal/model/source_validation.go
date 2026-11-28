package model

import (
	"fmt"          // 固定文案包裹业务错误，不把整个 payload 返回。
	"regexp"       // owner/repo、SHA 和 delivery 的明确格式。
	"strings"      // 检查 ref 的范围和零字符。
	"unicode/utf8" // PostgreSQL text 只接受有效 UTF-8。
)

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$`) // 路径恰好两段。
var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)                    // 匹配 GitHub 标准 40 位 SHA-1 提交哈希。
var deliveryPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)       // 真实 UUID 和本地演示 ID 都可使用。

func ValidRepo(repo string) bool {
	parts := strings.Split(repo, "/")
	return len(repo) <= 256 && repoPattern.MatchString(repo) && parts[1] != "." && parts[1] != ".."
}

// Validate 是领域校验；即使未来 Worker 绕过 HTTP，也不能用任意字符串构造 API 路径。
func (s GitHubSource) Validate() error {
	if !ValidRepo(s.Repo) || !deliveryPattern.MatchString(s.DeliveryID) {
		return fmt.Errorf("%w: repo 或 delivery_id 格式错误", ErrInvalidInput)
	}
	zero := strings.Repeat("0", 40) // 分支新建/删除的全零 SHA 不代表真实提交。
	if !shaPattern.MatchString(s.BaseSHA) || !shaPattern.MatchString(s.HeadSHA) || s.BaseSHA == zero || s.HeadSHA == zero {
		return fmt.Errorf("%w: 必须提供两个非全零的 40 位提交 SHA", ErrInvalidInput)
	}
	if s.Ref == "" || len(s.Ref) > 1024 || !utf8.ValidString(s.Ref) || strings.ContainsRune(s.Ref, '\x00') {
		return fmt.Errorf("%w: ref 必须是有效的非空文本", ErrInvalidInput)
	}
	switch s.Event {
	case "push":
		if !strings.HasPrefix(s.Ref, "refs/heads/") || s.PRNumber != 0 || s.Action != "" {
			return fmt.Errorf("%w: push 来源不合法", ErrInvalidInput)
		}
	case "pull_request":
		if s.PRNumber < 1 {
			return fmt.Errorf("%w: PR 编号必须为正数", ErrInvalidInput)
		}
		switch s.Action {
		case "opened", "reopened", "synchronize", "ready_for_review":
		default:
			return fmt.Errorf("%w: 不支持的 PR action", ErrInvalidInput)
		}
	default:
		return fmt.Errorf("%w: 不支持的事件", ErrInvalidInput)
	}
	return nil
}
