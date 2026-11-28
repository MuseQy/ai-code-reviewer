package config_test

import (
	"testing"
	"time"

	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/model"
)

func cleanRoutingEnv(t *testing.T) {
	t.Helper()
	cleanEnv(t)
	for _, key := range []string{
		"LLM_ROUTING_ENABLED",
		"ROUTING_MAX_CHEAP_FILES", "ROUTING_MAX_CHEAP_LINES", "ROUTING_SENSITIVE_PATHS",
		"ROUTING_ESCALATE_ON_INVALID", "ROUTING_ESCALATE_ON_HIGH",
		"LLM_CHEAP_BASE_URL", "LLM_CHEAP_API_KEY", "LLM_CHEAP_MODEL", "LLM_CHEAP_TIMEOUT",
		"LLM_CHEAP_MAX_OUTPUT_TOKENS", "LLM_CHEAP_TOKEN_LIMIT_FIELD", "LLM_CHEAP_RESPONSE_FORMAT",
		"LLM_CHEAP_PRICE_VERSION", "LLM_CHEAP_INPUT_USD_PER_MILLION", "LLM_CHEAP_OUTPUT_USD_PER_MILLION",
		"LLM_FLAGSHIP_BASE_URL", "LLM_FLAGSHIP_API_KEY", "LLM_FLAGSHIP_MODEL", "LLM_FLAGSHIP_TIMEOUT",
		"LLM_FLAGSHIP_MAX_OUTPUT_TOKENS", "LLM_FLAGSHIP_TOKEN_LIMIT_FIELD", "LLM_FLAGSHIP_RESPONSE_FORMAT",
		"LLM_FLAGSHIP_PRICE_VERSION", "LLM_FLAGSHIP_INPUT_USD_PER_MILLION", "LLM_FLAGSHIP_OUTPUT_USD_PER_MILLION",
	} {
		t.Setenv(key, "")
	}
}

func TestRoutingConfigDisabledByDefaultAndDemoDefaults(t *testing.T) {
	cleanRoutingEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := config.LoadRouting(cfg, model.Pricing{})
	if err != nil || rc.Enabled {
		t.Fatalf("expected routing disabled by default, got enabled=%v err=%v", rc.Enabled, err)
	}

	t.Setenv("LLM_ROUTING_ENABLED", "true")
	rc, err = config.LoadRouting(cfg, model.Pricing{})
	if err != nil {
		t.Fatal(err)
	}
	if !rc.Enabled || rc.Cheap.Model != "demo-cheap-v1" || rc.Flagship.Model != "demo-flagship-v1" || !rc.Policy.EscalateOnInvalid || rc.Policy.EscalateOnHigh {
		t.Fatalf("unexpected demo routing config: %+v", rc)
	}
}

func TestRoutingConfigTwoModelsAndTwoPriceTables(t *testing.T) {
	cleanRoutingEnv(t)
	t.Setenv("REVIEW_MODE", "openai-compatible")
	t.Setenv("LLM_BASE_URL", "https://api.example.com/v1")
	t.Setenv("LLM_API_KEY", "shared-key")
	t.Setenv("LLM_TIMEOUT", "40s")
	t.Setenv("LLM_ROUTING_ENABLED", "true")
	t.Setenv("ROUTING_MAX_CHEAP_FILES", "3")
	t.Setenv("ROUTING_MAX_CHEAP_LINES", "120")
	t.Setenv("ROUTING_SENSITIVE_PATHS", "auth, billing , payment")
	t.Setenv("ROUTING_ESCALATE_ON_HIGH", "true")

	t.Setenv("LLM_CHEAP_MODEL", "mini-fast")
	t.Setenv("LLM_CHEAP_TIMEOUT", "15s")
	t.Setenv("LLM_CHEAP_MAX_OUTPUT_TOKENS", "1024")
	t.Setenv("LLM_CHEAP_PRICE_VERSION", "2026-cheap")
	t.Setenv("LLM_CHEAP_INPUT_USD_PER_MILLION", "0.15")
	t.Setenv("LLM_CHEAP_OUTPUT_USD_PER_MILLION", "0.60")

	t.Setenv("LLM_FLAGSHIP_BASE_URL", "https://flagship.example.com/v1")
	t.Setenv("LLM_FLAGSHIP_API_KEY", "flagship-key")
	t.Setenv("LLM_FLAGSHIP_MODEL", "pro-flagship")
	t.Setenv("LLM_FLAGSHIP_MAX_OUTPUT_TOKENS", "4096")
	t.Setenv("LLM_FLAGSHIP_PRICE_VERSION", "2026-flagship")
	t.Setenv("LLM_FLAGSHIP_INPUT_USD_PER_MILLION", "5.0")
	t.Setenv("LLM_FLAGSHIP_OUTPUT_USD_PER_MILLION", "15.0")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := config.LoadRouting(cfg, model.Pricing{})
	if err != nil {
		t.Fatal(err)
	}
	if rc.Cheap.BaseURL != "https://api.example.com/v1" || rc.Cheap.APIKey != "shared-key" || rc.Cheap.Model != "mini-fast" ||
		rc.Cheap.Timeout != 15*time.Second || rc.Cheap.MaxOutputTokens != 1024 ||
		rc.Cheap.Pricing.InputPerMillion != "0.15" || rc.Cheap.Pricing.OutputPerMillion != "0.60" || rc.Cheap.Pricing.Model != "mini-fast" {
		t.Fatalf("unexpected cheap endpoint: %+v", rc.Cheap)
	}
	if rc.Flagship.BaseURL != "https://flagship.example.com/v1" || rc.Flagship.APIKey != "flagship-key" || rc.Flagship.Model != "pro-flagship" ||
		rc.Flagship.Timeout != 40*time.Second || rc.Flagship.MaxOutputTokens != 4096 ||
		rc.Flagship.Pricing.InputPerMillion != "5.0" || rc.Flagship.Pricing.OutputPerMillion != "15.0" || rc.Flagship.Pricing.Model != "pro-flagship" {
		t.Fatalf("unexpected flagship endpoint: %+v", rc.Flagship)
	}
	if rc.Policy.MaxCheapFiles != 3 || rc.Policy.MaxCheapLines != 120 || !rc.Policy.EscalateOnHigh || len(rc.Policy.SensitivePaths) != 3 {
		t.Fatalf("unexpected routing policy: %+v", rc.Policy)
	}
}

func TestRoutingConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"bad_bool", map[string]string{"LLM_ROUTING_ENABLED": "maybe"}},
		{"missing_models_in_real_mode", map[string]string{"REVIEW_MODE": "openai-compatible", "LLM_ROUTING_ENABLED": "true"}},
		{"bad_max_files", map[string]string{"LLM_ROUTING_ENABLED": "true", "ROUTING_MAX_CHEAP_FILES": "0"}},
		{"bad_max_lines", map[string]string{"LLM_ROUTING_ENABLED": "true", "ROUTING_MAX_CHEAP_LINES": "-1"}},
		{"incomplete_cheap_price", map[string]string{"LLM_ROUTING_ENABLED": "true", "LLM_CHEAP_INPUT_USD_PER_MILLION": "0.15"}},
		{"incomplete_flagship_price", map[string]string{"LLM_ROUTING_ENABLED": "true", "LLM_FLAGSHIP_OUTPUT_USD_PER_MILLION": "10"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanRoutingEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.LoadRouting(cfg, model.Pricing{}); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
