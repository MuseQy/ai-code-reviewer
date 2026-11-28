// Package reviewer 提供可替换的审查器实现；Service 不需要知道如何调用大模型。
package reviewer

import (
	"context" // 即使不联网，也遵守取消约定。
	"strings" // 兼容示例文件最后的单个换行。

	"ai-code-reviewer/internal/model" // 统一业务输入和输出。
)

// demoCode 是 examples/create-review.json 中的固定示例，不是通用漏洞检测规则。
const demoCode = "func divide(a, b int) int {\n    return a / b\n}"

// DemoReviewer 不需要状态；离线模式只演示接口、数据结构和保存查询流程。
type DemoReviewer struct{}

// NewDemo 返回满足 service.Reviewer 接口的对象；Go 不需要显式 implements。
func NewDemo() *DemoReviewer {
	return &DemoReviewer{}
}

// Review 仅对已知样例返回预设问题，其余输入返回“未分析”，从不假装已经调用 AI。
func (d *DemoReviewer) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	if err := ctx.Err(); err != nil {
		return model.ReviewResult{}, err // 请求取消后不再工作。
	}
	result := model.ReviewResult{
		Summary: "离线演示：未调用 AI，也未分析这段代码；空问题列表不表示代码安全。",
		Issues:  make([]model.Issue, 0), // 初始化为空数组，让 JSON 输出 [] 而非 null。
		Metadata: model.ReviewMetadata{
			Provider:      "demo",           // 明确标识离线模拟结果，避免与真实模型混淆。
			Model:         "fixture-v1",     // 固定样例的版本名，并非真实模型名。
			PromptVersion: "not-applicable", // 没有向模型发送 Prompt。
			Usage:         nil,              // 未发生供应商调用，所以用量不适用。
		},
	}
	if input.Changes != nil {
		result.Summary = "离线 Diff 演示：未调用 AI，未对任意代码做分析；请人工核验。"
		for _, file := range input.Changes.Files {
			if file.Path == "divide.go" && file.Patch == DemoPatch && input.Changes.AllowsLocation(file.Path, 4) {
				result.Summary = "离线 Diff 演示：命中固定样例，返回预设除零问题；未调用 AI。"
				result.Issues = append(result.Issues, model.Issue{File: file.Path, Line: 4, Severity: "high", Message: "当 b 为 0 时，整数除法引发 panic。", Suggestion: "检查 b == 0 并返回 error。"})
			}
		}
		return result, nil
	}
	code := strings.ReplaceAll(input.Code, "\r\n", "\n")                      // 在副本中兼容 Windows 行尾。
	if input.Language == "go" && strings.TrimSuffix(code, "\n") == demoCode { // 只匹配这一个已知例子。
		result.Summary = "离线演示：命中内置除零样例，返回预设问题；未调用 AI。"
		result.Issues = []model.Issue{{
			Severity:   "high",
			Line:       2, // 固定样例的第二行就是除法语句。
			Message:    "当 b 为 0 时，整数除法会引发 panic。",
			Suggestion: "先判断 b == 0，再考虑返回 (int, error) 让调用方处理非法输入。",
		}}
	}
	return result, nil // 没有网络或收费操作，latency_ms 保持 0。
}

// FailureDemo 只用于本机验收失败持久化，不联网、不消耗 Token。
type FailureDemo struct{}

func NewFailureDemo() *FailureDemo { return &FailureDemo{} } // 显式选择此模式才会启用。
func (d *FailureDemo) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	if err := ctx.Err(); err != nil {
		return model.ReviewResult{}, err
	}
	return model.ReviewResult{}, model.ErrUpstream // 故意返回可识别的上游失败。
}
