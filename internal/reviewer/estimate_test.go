package reviewer_test

import (
	"strings"
	"testing"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
)

func TestEstimateTokensCharClassV2(t *testing.T) {
	asciiInput := model.ReviewInput{
		Language: "go",
		Code:     strings.Repeat("func computeSum(a, b int) int { return a + b }\n", 20),
	}
	byteEst, err := reviewer.EstimatePrompt(asciiInput)
	if err != nil {
		t.Fatal(err)
	}
	tokenEst, err := reviewer.EstimateTokens(asciiInput)
	if err != nil {
		t.Fatal(err)
	}
	if tokenEst <= 0 || tokenEst >= byteEst {
		t.Fatalf("expected char-class-v2 (%d) < byte-v1 (%d) for ASCII Go code", tokenEst, byteEst)
	}

	cjkInput := model.ReviewInput{
		Language: "go",
		Code:     strings.Repeat("// 中文注释用于验证非ASCII字符权重\n", 20),
	}
	cjkEst, err := reviewer.EstimateTokens(cjkInput)
	if err != nil {
		t.Fatal(err)
	}
	if cjkEst <= 100 {
		t.Fatalf("expected conservative CJK token estimate, got %d", cjkEst)
	}

	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "char-class-v2", true},
		{"char-class-v2", "char-class-v2", true},
		{"byte-v1", "byte-v1", true},
		{"unknown", "", false},
	} {
		fn, name, err := reviewer.ResolveEstimator(tc.in)
		if (err == nil) != tc.ok || (tc.ok && (fn == nil || name != tc.want)) {
			t.Fatalf("ResolveEstimator(%q) = (%v, %q, %v)", tc.in, fn != nil, name, err)
		}
	}
}
