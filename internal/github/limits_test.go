package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
)

func TestFileBudgetsAndPatchCompleteness(t *testing.T) {
	// 不仅检测坏 JSON，还验证“合法 JSON 里缺失部分 Diff”必须拒绝，不能少审后返回成功。
	file := func(name, patch string, added, removed int) map[string]any {
		return map[string]any{"filename": name, "status": "modified", "patch": patch, "additions": added, "deletions": removed}
	}
	many := []any{}
	for i := 0; i < github.MaxFiles+1; i++ {
		many = append(many, file(fmt.Sprintf("%d.go", i), "@@ -0,0 +1 @@\n+x", 1, 0))
	}
	for _, tc := range []struct {
		name     string
		files    []any
		expected error
	}{
		{"too_many_files", many, model.ErrDiffLimit},
		{"too_many_bytes", []any{file("x", "@@ -0,0 +1 @@\n+"+strings.Repeat("x", github.MaxDiffBytes), 1, 0)}, model.ErrDiffLimit},
		{"missing_hunk", []any{file("x", "@@ -0,0 +1 @@\n+one", 2, 0)}, model.ErrDiffLimit},
		{"wrong_deletions", []any{file("x", "@@ -1 +1 @@\n-old\n+new", 1, 0)}, model.ErrDiffLimit},
		{"duplicate_path", []any{file("x", "@@ -0,0 +1 @@\n+one", 1, 0), file("x", "@@ -0,0 +1 @@\n+two", 1, 0)}, model.ErrGitHub},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"base_commit": map[string]string{"sha": fixture.BaseSHA}, "merge_base_commit": map[string]string{"sha": fixture.BaseSHA}, "files": tc.files})
			}))
			defer server.Close()
			client, _ := github.NewClient(server.URL, "", time.Second)
			_, err := client.Fetch(context.Background(), source())
			if !errors.Is(err, tc.expected) {
				t.Fatalf("expected %v got %v", tc.expected, err)
			}
		})
	}
}
