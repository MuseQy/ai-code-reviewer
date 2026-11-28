package config

import "testing"

func TestTokenConfigValidation(t *testing.T) {
	for _, k := range []string{"TOKEN_CONTEXT_WINDOW", "TOKEN_SAFETY_MARGIN", "TOKEN_MAX_CHUNKS", "TOKEN_MAX_TOTAL_PROMPT", "TOKEN_FILTER_ENABLED", "LLM_PRICE_VERSION", "LLM_INPUT_USD_PER_MILLION", "LLM_OUTPUT_USD_PER_MILLION"} {
		t.Setenv(k, "")
	}
	if _, _, err := LoadTokens(2048, "test"); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ k, v string }{{"TOKEN_CONTEXT_WINDOW", "2048"}, {"TOKEN_MAX_CHUNKS", "0"}, {"TOKEN_MAX_TOTAL_PROMPT", "-1"}, {"TOKEN_SAFETY_MARGIN", "20000"}, {"TOKEN_FILTER_ENABLED", "maybe"}, {"LLM_INPUT_USD_PER_MILLION", "2.5"}} {
		t.Run(item.k, func(t *testing.T) {
			t.Setenv(item.k, item.v)
			if _, _, err := LoadTokens(2048, "test"); err == nil {
				t.Fatal("bad configuration accepted")
			}
		})
	}
}
