package agent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
)

func TestToolScopeAndBounds(t *testing.T) {
	ctx := context.Background()
	idx, err := repocontext.Build(ctx, repocontext.Snapshot{Files: map[string]string{
		"lib/foo.go":  "package lib\n// Valid checks positivity.\nfunc Valid(i int)bool{return i>0}\ntype Config struct{ Limit int }\nconst MaxA, MaxB = 10, 20\n",
		"main.go":     "package main\nimport \"example.com/lib\"\nfunc ok()bool{return lib.Valid(1)}",
		"vendor/a.go": "package lib\nconst Key = \"forbidden\"",
		"long.go":     "package lib\n//" + strings.Repeat("字", 5000) + "\n",
		"dense.go":    "package lib\nconst S = `" + strings.Repeat(`"<>&\"\\`, 500) + "`\n",
		".env":        "forbidden",
	}})
	if err != nil {
		t.Fatal(err)
	}
	tools := agent.Tools{
		Index:   func(context.Context) (*repocontext.Index, bool, string) { return idx, true, "ready" },
		Changes: &model.ChangeSet{Files: []model.ChangedFile{{Path: "main.go", Patch: "@@ -1 +1 @@\n-a\n+b"}}},
		History: func(context.Context) (*model.PreviousReview, error) {
			return &model.PreviousReview{Summary: "older summary"}, nil
		},
	}
	for _, tc := range []struct{ name, args, status, want string }{
		{"get_file", `{"path":"lib/foo.go","start_line":2,"max_lines":5}`, "ok", "func Valid"},
		{"get_function", `{"symbol":"Valid"}`, "ok", "lib/foo.go"},
		{"get_symbol", `{"symbol":"Config"}`, "ok", "type Config struct"},
		{"get_symbol", `{"symbol":"MaxB"}`, "ok", "MaxB = 10, 20"},
		{"find_references", `{"symbol":"Valid","path":"lib/foo.go"}`, "ok", "lib.Valid(1)"},
		{"search_code", `{"query":"example.com"}`, "ok", "main.go"},
		{"search_code", `{"query":"\treturn"}`, "not_found", ""},
		{"get_diff", `{}`, "ok", "main.go"},
		{"get_diff", ``, "ok", "main.go"},
		{"get_diff", `{"path":"main.go","start_line":3,"max_lines":1}`, "ok", "+b"},
		{"get_review_history", `{}`, "ok", "older summary"},
		{"get_review_history", ``, "ok", "older summary"},
		{"get_file", `{"path":"long.go"}`, "ok", `"truncated":true`},
		{"get_file", `{"path":"dense.go"}`, "ok", `"truncated":true`},
		{"get_diff", `{"path":"lib/foo.go"}`, "not_found", ""},
		{"get_file", `{"path":"vendor/a.go"}`, "not_found", ""},
		{"get_file", `{"path":".env"}`, "not_found", ""},
		{"get_file", `{"path":"../outside.go"}`, "invalid_arguments", ""},
		{"get_file", `{"path":"C:\\file.go"}`, "invalid_arguments", ""},
		{"get_file", `{"path":"main.go","ref":"branch"}`, "invalid_arguments", ""},
		{"get_file", `{"path":"main.go","start_line":0}`, "invalid_arguments", ""},
		{"get_file", `{"path":"main.go","max_lines":41}`, "invalid_arguments", ""},
		{"get_file", `null`, "invalid_arguments", ""},
		{"get_review_history", `{"pr_number":8}`, "invalid_arguments", ""},
		{"get_function", `{"path":"main.go"}`, "invalid_arguments", ""},
		{"search_code", `{"query":""}`, "invalid_arguments", ""},
		{"search_code", `{"query":"a"}{}`, "invalid_arguments", ""},
		{"search_code", `{"query":".*"}`, "not_found", ""},
		{"run_shell", `{}`, "denied", ""},
	} {
		body, ev := tools.Execute(ctx, tc.name, tc.args)
		if ev.Status != tc.status || !strings.Contains(body, tc.want) || strings.Contains(body, "forbidden") || len(body) > 4096 {
			t.Errorf("%s %s: %+v body=%s", tc.name, tc.args, ev, body)
		}
	}
	tools.History = func(context.Context) (*model.PreviousReview, error) { return nil, errors.New("private info") }
	if body, _ := tools.Execute(ctx, "get_review_history", "{}"); body != `{"status":"unavailable"}` {
		t.Fatal(body)
	}
}
