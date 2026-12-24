package reviewer // 对大模型输出执行严格边界校验，与网络传输层解耦便于独立单测。

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"ai-code-reviewer/internal/model"
)

// reviewDocument 只允许模型决定报告内容；不接收来源、用量或任务状态。
type reviewDocument struct {
	Summary *string        `json:"summary"` // 指针区分字段缺失/null 与正常字符串。
	Issues  *[]model.Issue `json:"issues"`  // 缺失/null 要拒绝；空数组 [] 合法。
}

// parseReport 不“修复”模型输出，也不剥离 Markdown，以免掩盖协议不可靠的问题。
func parseReport(content string, input model.ReviewInput) (model.ReviewResult, error) {
	decoder := json.NewDecoder(strings.NewReader(content)) // 对内层字符串做第二次 JSON 解码。
	decoder.DisallowUnknownFields()                        // 连 issue 内的拼错字段也拒绝。
	var document reviewDocument
	if err := decoder.Decode(&document); err != nil {
		return model.ReviewResult{}, invalidResult("审查内容不是约定的 JSON 对象")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF { // 防止两个对象或 JSON 后追加解释文字。
		return model.ReviewResult{}, invalidResult("审查内容必须只有一个 JSON 对象")
	}
	if document.Summary == nil || !validText(*document.Summary) || document.Issues == nil {
		return model.ReviewResult{}, invalidResult("summary 必须非空且不超过 4000 字节，issues 必须为数组")
	}
	if len(*document.Issues) > 50 { // 本地也约束问题数量，不只依赖 Prompt。
		return model.ReviewResult{}, invalidResult("issues 不能超过 50 项")
	}
	lineCount := strings.Count(input.Code, "\n") + 1 // 与 buildMessages 的拆行约定相同，末尾空行也计数。
	for _, issue := range *document.Issues {         // 逐项检查枚举、行号和必要文字。
		if issue.Severity != "high" && issue.Severity != "medium" && issue.Severity != "low" {
			return model.ReviewResult{}, invalidResult("severity 必须为 high、medium 或 low")
		}
		if input.Changes != nil {
			if !input.Changes.AllowsLocation(issue.File, issue.Line) {
				return model.ReviewResult{}, invalidResult("issue 必须定位到 Diff 中已知文件的新增行")
			}
		} else if issue.File != "" && issue.File != input.File {
			return model.ReviewResult{}, invalidResult("issue.file 与手动输入不匹配")
		}
		if input.Changes == nil && (issue.Line < 1 || issue.Line > lineCount) {
			return model.ReviewResult{}, invalidResult("issue 行号超出原始代码范围")
		}
		if !validText(issue.Message) || !validText(issue.Suggestion) {
			return model.ReviewResult{}, invalidResult("message 和 suggestion 必须非空且各不超过 4000 字节")
		}
	}
	return model.ReviewResult{Summary: *document.Summary, Issues: *document.Issues}, nil // 元信息稍后由适配器补齐。
}

// stripSingleJSONFence 仅剥离完整包裹单个 JSON 对象的一层 Markdown 代码围栏，
// 用于省略 response_format 的 Agent 路径。任何围栏外解释文字或多段围栏均保持原样交由 parseReport 拒绝。
func stripSingleJSONFence(content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "```") {
		return content
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return content
	}
	header := strings.TrimSpace(strings.TrimSuffix(trimmed[3:nl], "\r"))
	if header != "" && !strings.EqualFold(header, "json") {
		return content
	}
	rest := trimmed[nl+1:]
	var inner string
	switch {
	case strings.HasSuffix(rest, "\r\n```"):
		inner = rest[:len(rest)-5]
	case strings.HasSuffix(rest, "\n```"):
		inner = rest[:len(rest)-4]
	default:
		return content
	}
	if strings.Contains(inner, "```") {
		return content
	}
	return strings.TrimSpace(inner)
}

// validText 限制文本体积；len 计算字节数，不是中文字符数或 Token 数。
func validText(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 4000 && !strings.ContainsRune(value, '\x00') // PostgreSQL text 不支持 U+0000。
}

// invalidResult 保留 errors.Is 可识别的类别；detail 必须由程序提供，不能来自模型原文。
func invalidResult(detail string) error {
	return fmt.Errorf("%w: %s", model.ErrInvalidResult, detail)
}
