package reviewer // Prompt 组织属于适配层，不放入 HTTP Handler。

import (
	_ "embed"       // 仅引入编译器嵌入文件能力，因此用空白标识符导入。
	"encoding/json" // 把语言名和编号后的代码编码成用户消息。
	"fmt"           // 给每一行加上明确的行号。
	"strings"       // Split 拆行，Builder 减少字符串反复分配。

	"ai-code-reviewer/internal/model"
)

// PromptVersion 是实验和未来缓存的一部分；修改 prompt.txt 后应同步提升版本。
const PromptVersion = "review-v2-diff"

// systemPrompt 在编译时嵌入；运行时不依赖当前工作目录能否找到 prompt.txt。
// 修改文本后要重新 go run / go build，已经运行的二进制不会热更新。
//
//go:embed prompt.txt
var systemPrompt string

// diffPrompt 单独说明新增行定位，手动代码仍使用原有编号契约。
//
//go:embed diff_prompt.txt
var diffPrompt string

// buildMessages 分开固定指令和用户代码；角色分离能降低混淆，但不是提示注入的绝对防线。
func buildMessages(input model.ReviewInput) ([]chatMessage, error) {
	if input.Changes != nil {
		data, err := json.Marshal(input.Changes) // 文件路径、patch、added_lines 一起发送，避免混淆多文件行号。
		if err != nil {
			return nil, fmt.Errorf("encode diff message: %w", err)
		}
		return []chatMessage{{Role: "system", Content: diffPrompt}, {Role: "user", Content: string(data)}}, nil
	}
	var numbered strings.Builder                               // 零值即可使用，收集完整编号文本。
	for index, line := range strings.Split(input.Code, "\n") { // index 从 0 开始，换行分隔的空行也计数。
		fmt.Fprintf(&numbered, "%d | %s\n", index+1, line) // 只改变发给模型的副本，不改原始代码。
	}
	payload := struct { // 用结构体和 json.Marshal 正确转义引号、反斜线与换行。
		Language string `json:"language"`
		Code     string `json:"code_with_line_numbers"`
	}{Language: input.Language, Code: numbered.String()}
	data, err := json.Marshal(payload) // Go 数据 → JSON 字节；不是直接用字符串拼 JSON。
	if err != nil {
		return nil, fmt.Errorf("encode user message: %w", err)
	}
	return []chatMessage{
		{Role: "system", Content: systemPrompt}, // 固定审查规则。
		{Role: "user", Content: string(data)},   // 不可信的待审查内容，作为数据发送。
	}, nil
}
