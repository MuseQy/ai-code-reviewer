package reviewer

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"ai-code-reviewer/internal/model"
)

// EstimatePrompt 使用与真正请求完全相同的 buildMessages，避免只计算 patch 而漏掉指令、JSON 和行号。
// byte-v1：每个 UTF-8 字节记一个估算单位，再加消息包装余量。刻意偏保守，中文也不按“4 字符=1 Token”。
// 保留给历史单测与需要极端保守估算的场景。
func EstimatePrompt(input model.ReviewInput) (int, error) {
	messages, err := buildMessages(input)
	if err != nil {
		return 0, err
	}
	n := 32
	for _, message := range messages {
		n += len(message.Role) + len(message.Content) + 16
	}
	return n, nil
}

// EstimateTokens（char-class-v2）区分 ASCII 代码字符与非 ASCII（如中文/Emoji）字符：
//   - ASCII 字符按保守的约 3 字节/Token（真实英文代码通常在 3.5~4 字节/Token）估算，避免 byte-v1 对代码高估 3~4 倍导致无意义分块；
//   - 非 ASCII 字符（CJK 等）按约 1.5 Token/字符保守估算，防止中文注释/Prompt 低估爆窗口；
//   - 额外计入消息角色与协议包装余量。
func EstimateTokens(input model.ReviewInput) (int, error) {
	messages, err := buildMessages(input)
	if err != nil {
		return 0, err
	}
	total := 16
	for _, message := range messages {
		total += 8 + estimateStringTokens(message.Role) + estimateStringTokens(message.Content)
	}
	return total, nil
}

func estimateStringTokens(s string) int {
	asciiBytes := 0
	nonASCII := 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			asciiBytes++
			i++
		} else {
			_, size := utf8.DecodeRuneInString(s[i:])
			nonASCII++
			i += size
		}
	}
	asciiTokens := (asciiBytes + 2) / 3
	nonASCIITokens := (nonASCII*3 + 1) / 2
	return asciiTokens + nonASCIITokens
}

// ResolveEstimator 按配置名称返回对应的估算函数与规范名称。
func ResolveEstimator(name string) (func(model.ReviewInput) (int, error), string, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "char-class-v2":
		return EstimateTokens, "char-class-v2", nil
	case "byte-v1":
		return EstimatePrompt, "byte-v1", nil
	default:
		return nil, "", fmt.Errorf("TOKEN_ESTIMATOR 必须为 char-class-v2 或 byte-v1")
	}
}
