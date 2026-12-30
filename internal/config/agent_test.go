package config_test

import (
	"ai-code-reviewer/internal/config"
	"testing"
)

func TestAgentOptions(t *testing.T) {
	for _, key := range []string{"AGENT_ENABLED", "AGENT_MAX_TOOL_CALLS", "AGENT_ESCALATION_TOOL_CALLS", "AGENT_MAX_ROUNDS", "AGENT_MAX_TOKENS"} {
		t.Setenv(key, "")
	}
	o, err := config.LoadAgent("demo")
	if err != nil || o.Enabled || o.MaxRounds != 4 || o.MaxTools != 6 || o.EscalationTools != 3 || o.MaxTokens != 100000 {
		t.Fatal(o, err)
	}
	t.Setenv("AGENT_ENABLED", "true")
	if _, err := config.LoadAgent("demo"); err == nil {
		t.Fatal("demo accepted")
	}
	if _, err := config.LoadAgent("openai-compatible"); err != nil {
		t.Fatal(err)
	}
	t.Run("explicit_escalation_reserve", func(t *testing.T) {
		t.Setenv("AGENT_MAX_TOOL_CALLS", "12")
		t.Setenv("AGENT_ESCALATION_TOOL_CALLS", "5")
		got, err := config.LoadAgent("openai-compatible")
		if err != nil || got.MaxTools != 12 || got.EscalationTools != 5 {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("explicit_zero_disables_reserve", func(t *testing.T) {
		t.Setenv("AGENT_ESCALATION_TOOL_CALLS", "0")
		got, err := config.LoadAgent("openai-compatible")
		if err != nil || got.EscalationTools != 0 {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("auto_reserve_caps_at_4", func(t *testing.T) {
		t.Setenv("AGENT_MAX_TOOL_CALLS", "14")
		t.Setenv("AGENT_ESCALATION_TOOL_CALLS", "")
		got, err := config.LoadAgent("openai-compatible")
		if err != nil || got.EscalationTools != 4 {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	for key, value := range map[string]string{
		"AGENT_ENABLED":               "maybe",
		"AGENT_MAX_ROUNDS":            "1",
		"AGENT_MAX_TOOL_CALLS":        "33",
		"AGENT_ESCALATION_TOOL_CALLS": "6", // == 默认 MaxTools(6) 非法
		"AGENT_MAX_TOKENS":            "0",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := config.LoadAgent("openai-compatible"); err == nil {
				t.Fatal(key)
			}
		})
	}
	t.Run("negative_escalation_tools", func(t *testing.T) {
		t.Setenv("AGENT_ESCALATION_TOOL_CALLS", "-1")
		if _, err := config.LoadAgent("openai-compatible"); err == nil {
			t.Fatal("negative accepted")
		}
	})
}
