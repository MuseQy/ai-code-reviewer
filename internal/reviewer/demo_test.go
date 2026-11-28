package reviewer_test // 离线结果必须明确说明来源，不能误报其他代码已通过审查。

import (
	"context" // 构造测试调用。
	"strings" // 检查结果说明。
	"testing" // 标准测试框架。

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
)

// TestDemoFixture 验证固定例子和任意其他输入都保留模拟标记。
func TestDemoFixture(t *testing.T) {
	for _, tc := range []struct {
		code   string
		issues int
	}{
		{"func divide(a, b int) int {\n    return a / b\n}", 1},
		{"func add(a, b int) int { return a + b }", 0},
	} {
		result, err := reviewer.NewDemo().Review(context.Background(), model.ReviewInput{Language: "go", Code: tc.code})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Issues) != tc.issues || result.Issues == nil || result.Metadata.Provider != "demo" || result.Metadata.Usage != nil || !strings.Contains(result.Summary, "未调用 AI") {
			t.Fatalf("misleading demo output: %+v", result)
		}
	}
}
