package config

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// LoadTokens 由 Worker 读取；API 无需了解模型预算，token-demo 使用独立 CLI 参数。
func LoadTokens(maxOutput int, modelName string) (tokenreview.Options, model.Pricing, error) {
	o := tokenreview.Options{MaxOutput: maxOutput, Filter: true}
	for _, item := range []struct {
		name, def string
		target    *int
	}{
		{"TOKEN_CONTEXT_WINDOW", "16384", &o.ContextWindow},
		{"TOKEN_SAFETY_MARGIN", "512", &o.SafetyMargin},
		{"TOKEN_MAX_CHUNKS", "8", &o.MaxChunks},
		{"TOKEN_MAX_TOTAL_PROMPT", "100000", &o.MaxTotalPrompt},
	} {
		value, err := strconv.Atoi(envOr(item.name, item.def))
		if err != nil {
			return o, model.Pricing{}, fmt.Errorf("%s 必须为整数", item.name)
		}
		*item.target = value
	}
	var err error
	o.Filter, err = strconv.ParseBool(envOr("TOKEN_FILTER_ENABLED", "true"))
	if err != nil {
		return o, model.Pricing{}, fmt.Errorf("TOKEN_FILTER_ENABLED 必须为 true/false")
	}
	o.Estimator = strings.ToLower(envOr("TOKEN_ESTIMATOR", "char-class-v2"))
	p := model.Pricing{Model: modelName, Version: strings.TrimSpace(os.Getenv("LLM_PRICE_VERSION")), InputPerMillion: strings.TrimSpace(os.Getenv("LLM_INPUT_USD_PER_MILLION")), OutputPerMillion: strings.TrimSpace(os.Getenv("LLM_OUTPUT_USD_PER_MILLION"))}
	if err := o.Validate(); err != nil {
		return o, p, err
	}
	return o, p, tokenreview.ValidatePricing(p)
}
