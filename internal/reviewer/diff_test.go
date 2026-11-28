package reviewer // 在这里直接检查 Prompt 与解析边界，防止文件/行号幻觉写入数据库。

import (
	"ai-code-reviewer/internal/model"
	"strings"
	"testing"
)

func TestDiffPromptAndLocations(t *testing.T) {
	input := model.ReviewInput{Changes: &model.ChangeSet{Files: []model.ChangedFile{{Path: "divide.go", Patch: DemoPatch, AddedLines: []int{4}}}}}
	good := `{"summary":"test","issues":[{"file":"divide.go","line":4,"severity":"high","message":"m","suggestion":"s"}]}`
	if _, err := parseReport(good, input); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(good, `"line":4`, `"line":5`, 1), strings.Replace(good, "divide.go", "other.go", 1), strings.Replace(good, `"file":"divide.go",`, "", 1)} {
		if _, err := parseReport(bad, input); err == nil {
			t.Fatal("unknown file or non-added line accepted")
		}
	}
	messages, err := buildMessages(input)
	if err != nil || !strings.Contains(messages[1].Content, `"added_lines":[4]`) || !strings.Contains(messages[0].Content, "新文件行号") {
		t.Fatalf("wrong diff prompt: %v", err)
	}
}
