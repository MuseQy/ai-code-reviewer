package config_test

import (
	"ai-code-reviewer/internal/config"
	"testing"
)

func TestAgentOptions(t *testing.T) {
	for _, key := range []string{"AGENT_ENABLED", "AGENT_MAX_TOOL_CALLS", "AGENT_MAX_ROUNDS", "AGENT_MAX_TOKENS"} {
		t.Setenv(key, "")
	}
	o, err := config.LoadAgent("demo")
	if err != nil || o.Enabled || o.MaxRounds != 4 || o.MaxTools != 6 || o.MaxTokens != 100000 {
		t.Fatal(o, err)
	}
	t.Setenv("AGENT_ENABLED", "true")
	if _, err := config.LoadAgent("demo"); err == nil {
		t.Fatal("demo accepted")
	}
	if _, err := config.LoadAgent("openai-compatible"); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"AGENT_ENABLED": "maybe", "AGENT_MAX_ROUNDS": "1", "AGENT_MAX_TOOL_CALLS": "33", "AGENT_MAX_TOKENS": "0"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := config.LoadAgent("openai-compatible"); err == nil {
				t.Fatal(key)
			}
		})
	}
}
