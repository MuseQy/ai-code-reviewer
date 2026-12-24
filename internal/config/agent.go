package config

import (
	"ai-code-reviewer/internal/agent"
	"fmt"
	"strconv"
)

// LoadAgent 只由 Worker 读取。演示模式不伪装成支持原生工具调用的模型。
func LoadAgent(mode string) (agent.Options, error) {
	var o agent.Options
	var err error
	o.Enabled, err = strconv.ParseBool(envOr("AGENT_ENABLED", "false"))
	if err != nil {
		return o, fmt.Errorf("AGENT_ENABLED 必须为 true/false")
	}
	if o.Enabled && mode != "openai-compatible" {
		return o, fmt.Errorf("AGENT_ENABLED 需要 REVIEW_MODE=openai-compatible")
	}
	for _, item := range []struct {
		key, fallback string
		dst           *int
	}{
		{"AGENT_MAX_ROUNDS", "4", &o.MaxRounds},
		{"AGENT_MAX_TOOL_CALLS", "6", &o.MaxTools},
		{"AGENT_MAX_TOKENS", "100000", &o.MaxTokens},
	} {
		*item.dst, err = strconv.Atoi(envOr(item.key, item.fallback))
		if err != nil {
			return o, fmt.Errorf("%s 必须为整数", item.key)
		}
	}
	return o, o.Validate()
}
