package model // GitHub 只是输入来源，业务模型不依赖 GitHub HTTP 客户端。

import "errors"

var (
	ErrGitHub      = errors.New("GitHub API failed")                  // 网络、权限或响应格式失败。
	ErrGitHubBusy  = errors.New("GitHub API rate limited")            // 限流或配额耗尽。
	ErrDiffLimit   = errors.New("diff exceeds review scope")          // 不静默截断后声称完整审查。
	ErrPRHeadStale = errors.New("PR head has advanced past head_sha") // 回写前发现 PR 已推进到新提交，跳过旧报告自动评论。
)

// GitHubSource 是可持久化的事件快照；不保存凭证或 payload 中的 URL。
type GitHubSource struct {
	DeliveryID string `json:"delivery_id"` // 投递幂等键；生产入口对同一 ID 复用任务。
	Event      string `json:"event"`       // push 或 pull_request。
	Action     string `json:"action"`      // PR 的 opened/reopened/synchronize/ready_for_review。
	Repo       string `json:"repo"`        // owner/name；已经通过入口的仓库白名单。
	BaseSHA    string `json:"base_sha"`    // 事件发生时的基准提交，避免移动分支造成漂移。
	HeadSHA    string `json:"head_sha"`    // 本次要审查的固定提交。
	Ref        string `json:"ref"`         // push 的 refs/heads/... 或 PR 的 head.ref。
	PRNumber   int    `json:"pr_number"`   // push 为 0，PR 为正数。
}

// ChangedFile 保存 GitHub 返回的文本 patch 和本地解析得到的合法新增行号。
type ChangedFile struct {
	Path         string `json:"path"`                    // 新版本文件路径，不读取本机同名文件。
	PreviousPath string `json:"previous_path,omitempty"` // 重命名前的路径。
	Status       string `json:"status"`                  // added/modified/renamed 等 GitHub 文件状态。
	Patch        string `json:"patch"`                   // unified diff，保留 +、-、空格和 @@ 头。
	AddedLines   []int  `json:"added_lines"`             // 新文件中允许 issue 落点的行号。
}

type SkippedFile struct {
	Path   string `json:"path"`   // 被排除的文件。
	Reason string `json:"reason"` // removed / patch_unavailable / no_added_lines。
}

// ChangeSet 是实际获取并用于审查的快照，便于查询范围和将来设计分块。
type ChangeSet struct {
	MergeBaseSHA string        `json:"merge_base_sha"` // PR 三点比较的共同祖先。
	Files        []ChangedFile `json:"files"`          // 当前仅审查有新增行的文本变更。
	Skipped      []SkippedFile `json:"skipped"`        // 明确告诉用户哪些文件没有审查。
}

// AllowsLocation 统一行号契约，模型输出必须落在已保存的某文件新增行上。
func (c *ChangeSet) AllowsLocation(path string, line int) bool {
	if c == nil {
		return false
	} // 手动代码输入没有 Diff 定位表。
	for _, file := range c.Files { // 变更文件总数有明确上限，线性遍历即可满足性能要求。
		if file.Path != path {
			continue
		} // 同一个行号在不同文件中含义不同。
		for _, added := range file.AddedLines {
			if added == line {
				return true
			} // 找到经过解析验证的新增行。
		}
	}
	return false // 文件不存在、删除行、上下文行或越界行都不能作为落点。
}
