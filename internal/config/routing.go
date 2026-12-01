package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
)

// ModelEndpoint 封装单个模型层级（cheap 或 flagship）的独立端点、协议参数和合同价格表。
type ModelEndpoint struct {
	BaseURL         string
	APIKey          string
	Model           string
	Timeout         time.Duration
	MaxOutputTokens int
	TokenLimitField string
	ResponseFormat  string
	Temperature     *float64
	MaxRetries      int
	Pricing         model.Pricing
}

// RoutingConfig 维护两套模型配置、两套价格表及路由/升级策略。
type RoutingConfig struct {
	Enabled  bool
	Policy   tokenreview.RoutingPolicy
	Cheap    ModelEndpoint
	Flagship ModelEndpoint
}

// LoadRouting 读取双模型分级路由配置；LLM_ROUTING_ENABLED=false（默认）时保持原有单模型行为。
func LoadRouting(cfg Config, fallbackPricing model.Pricing) (RoutingConfig, error) {
	enabled, err := strconv.ParseBool(envOr("LLM_ROUTING_ENABLED", "false"))
	if err != nil {
		return RoutingConfig{}, fmt.Errorf("LLM_ROUTING_ENABLED 必须为 true/false")
	}
	out := RoutingConfig{
		Enabled: enabled,
		Policy:  tokenreview.DefaultRoutingPolicy(),
	}
	if !enabled {
		return out, nil
	}
	out.Policy.Enabled = true
	out.Policy.MaxCheapFiles, err = strconv.Atoi(envOr("ROUTING_MAX_CHEAP_FILES", "2"))
	if err != nil {
		return RoutingConfig{}, fmt.Errorf("ROUTING_MAX_CHEAP_FILES 必须为整数")
	}
	out.Policy.MaxCheapLines, err = strconv.Atoi(envOr("ROUTING_MAX_CHEAP_LINES", "80"))
	if err != nil {
		return RoutingConfig{}, fmt.Errorf("ROUTING_MAX_CHEAP_LINES 必须为整数")
	}
	out.Policy.EscalateOnInvalid, err = strconv.ParseBool(envOr("ROUTING_ESCALATE_ON_INVALID", "true"))
	if err != nil {
		return RoutingConfig{}, fmt.Errorf("ROUTING_ESCALATE_ON_INVALID 必须为 true/false")
	}
	out.Policy.EscalateOnHigh, err = strconv.ParseBool(envOr("ROUTING_ESCALATE_ON_HIGH", "false"))
	if err != nil {
		return RoutingConfig{}, fmt.Errorf("ROUTING_ESCALATE_ON_HIGH 必须为 true/false")
	}
	if rawPaths := strings.TrimSpace(os.Getenv("ROUTING_SENSITIVE_PATHS")); rawPaths != "" {
		parts := strings.Split(rawPaths, ",")
		cleaned := make([]string, 0, len(parts))
		for _, part := range parts {
			if s := strings.TrimSpace(part); s != "" {
				cleaned = append(cleaned, s)
			}
		}
		out.Policy.SensitivePaths = cleaned
	}
	if err := out.Policy.Validate(); err != nil {
		return RoutingConfig{}, err
	}

	cheapDefaultModel := ""
	flagshipDefaultModel := cfg.LLMModel
	if cfg.ReviewMode != "openai-compatible" {
		cheapDefaultModel = "demo-cheap-v1"
		if flagshipDefaultModel == "" {
			flagshipDefaultModel = "demo-flagship-v1"
		}
	}

	out.Cheap, err = loadEndpoint("LLM_CHEAP_", cfg, cheapDefaultModel, model.Pricing{})
	if err != nil {
		return RoutingConfig{}, err
	}
	out.Flagship, err = loadEndpoint("LLM_FLAGSHIP_", cfg, flagshipDefaultModel, fallbackPricing)
	if err != nil {
		return RoutingConfig{}, err
	}
	if cfg.ReviewMode == "openai-compatible" {
		if out.Cheap.Model == "" || out.Flagship.Model == "" {
			return RoutingConfig{}, fmt.Errorf("启用路由且为真实模式时，必须设置 LLM_CHEAP_MODEL 和 LLM_FLAGSHIP_MODEL（或 LLM_MODEL）")
		}
	}
	return out, nil
}

func loadEndpoint(prefix string, cfg Config, defaultModel string, fallbackPricing model.Pricing) (ModelEndpoint, error) {
	ep := ModelEndpoint{
		BaseURL:         envOr(prefix+"BASE_URL", cfg.LLMBaseURL),
		APIKey:          envOr(prefix+"API_KEY", cfg.LLMAPIKey),
		Model:           envOr(prefix+"MODEL", defaultModel),
		Timeout:         cfg.LLMTimeout,
		MaxOutputTokens: cfg.MaxOutputTokens,
		TokenLimitField: envOr(prefix+"TOKEN_LIMIT_FIELD", cfg.TokenLimitField),
		ResponseFormat:  envOr(prefix+"RESPONSE_FORMAT", cfg.ResponseFormat),
		Temperature:     cfg.LLMTemperature,
		MaxRetries:      cfg.LLMMaxRetries,
	}
	if raw := strings.TrimSpace(os.Getenv(prefix + "TIMEOUT")); raw != "" {
		t, err := durationEnv(prefix+"TIMEOUT", cfg.LLMTimeout.String())
		if err != nil {
			return ModelEndpoint{}, err
		}
		ep.Timeout = t
	}
	if raw := strings.TrimSpace(os.Getenv(prefix + "MAX_OUTPUT_TOKENS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return ModelEndpoint{}, fmt.Errorf("%sMAX_OUTPUT_TOKENS 必须为正整数", prefix)
		}
		ep.MaxOutputTokens = n
	}
	if raw := strings.TrimSpace(os.Getenv(prefix + "TEMPERATURE")); raw != "" {
		t, err := temperatureEnv(prefix+"TEMPERATURE", "0")
		if err != nil {
			return ModelEndpoint{}, err
		}
		ep.Temperature = t
	}
	if raw := strings.TrimSpace(os.Getenv(prefix + "MAX_RETRIES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 5 {
			return ModelEndpoint{}, fmt.Errorf("%sMAX_RETRIES 必须为 0..5 的整数", prefix)
		}
		ep.MaxRetries = n
	}

	ver := strings.TrimSpace(os.Getenv(prefix + "PRICE_VERSION"))
	inRate := strings.TrimSpace(os.Getenv(prefix + "INPUT_USD_PER_MILLION"))
	outRate := strings.TrimSpace(os.Getenv(prefix + "OUTPUT_USD_PER_MILLION"))
	if ver == "" && inRate == "" && outRate == "" {
		ep.Pricing = fallbackPricing
		if ep.Pricing.InputPerMillion != "" || ep.Pricing.OutputPerMillion != "" {
			ep.Pricing.Model = ep.Model
		}
	} else {
		ep.Pricing = model.Pricing{
			Model:            ep.Model,
			Version:          ver,
			InputPerMillion:  inRate,
			OutputPerMillion: outRate,
		}
	}
	if err := tokenreview.ValidatePricing(ep.Pricing); err != nil {
		return ModelEndpoint{}, fmt.Errorf("%s 价格配置无效: %w", prefix, err)
	}
	return ep, nil
}
