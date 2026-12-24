package reviewer // 这里只定义 Chat Completions 的网络格式，不把它们暴露给 Service。

import "ai-code-reviewer/internal/agent"

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chatMessage 只存在于一次审查的内存中，工具回复必须与 assistant 调用 ID 配对。
type chatMessage struct {
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	Role             string     `json:"role"`    // system 提供规则，user 提供输入。
	Content          string     `json:"content"` // 文本由 JSON 编码器处理转义。
}

// chatRequest 是“发给供应商的请求”，与用户提交到 /reviews 的请求是两种不同 JSON。
type chatRequest struct {
	Tools               []agent.Definition `json:"tools,omitempty"`
	Model               string             `json:"model"`                           // 由启动配置指定。
	Messages            []chatMessage      `json:"messages"`                        // 仅当前审查分块的指令、输入与工具对话。
	Stream              bool               `json:"stream"`                          // 固定 false，一次读取完整 JSON 响应。
	Temperature         *float64           `json:"temperature,omitempty"`           // 可选采样温度；代码审查通常设为 0 提升确定性。
	MaxCompletionTokens int                `json:"max_completion_tokens,omitempty"` // 默认字段；0 时省略。
	MaxTokens           int                `json:"max_tokens,omitempty"`            // 兼容部分供应商；只会设置两个字段中的一个。
	ResponseFormat      *responseFormat    `json:"response_format,omitempty"`       // prompt 模式用 nil 省略。
}

// responseFormat 使用基础 JSON 模式；具体字段是否合格仍由本地解析器检查。
type responseFormat struct {
	Type string `json:"type"` // json_object；不假设所有兼容供应商支持 JSON Schema。
}

// chatResponse 是外层供应商响应；忽略 id、created 等目前不需要的协议字段。
type chatResponse struct {
	Model   string     `json:"model"` // 供应商实际返回的模型标识。
	Choices []struct { // 不支持空 choices，且当前只请求和读取一个候选结果。
		FinishReason string `json:"finish_reason"` // Agent 中间轮可为 tool_calls，最终报告必须为 stop。
		Message      struct {
			ToolCalls        []toolCall `json:"tool_calls"`
			ReasoningContent string     `json:"reasoning_content"`
			Content          string     `json:"content"` // 内层审查 JSON 仍是一个字符串，需要第二次解析。
			Refusal          string     `json:"refusal"` // 某些模型拒绝回答时给出的字段，null 解码为零值。
		} `json:"message"`
	} `json:"choices"`
	Usage *struct { // 外层或内部字段缺失时用 nil 表达未知，不冒充 0。
		PromptTokens     *int `json:"prompt_tokens"`
		CompletionTokens *int `json:"completion_tokens"`
		TotalTokens      *int `json:"total_tokens"`
	} `json:"usage"`
}
