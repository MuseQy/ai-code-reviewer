package github_test // 从公开函数验证协议，不依赖实现中的私有变量。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
)

func source() model.GitHubSource {
	return model.GitHubSource{DeliveryID: "test-delivery", Event: "push", Repo: "acme/demo", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA, Ref: "refs/heads/main"}
}

func TestSignatureOfficialVector(t *testing.T) {
	// 直接使用 GitHub 文档的已知答案，避免发送端与接收端一起写错仍互相通过。
	secret, raw := "It's a Secret to Everybody", []byte("Hello, World!")
	signature := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !github.Verify(secret, raw, signature) {
		t.Fatal("official signature rejected")
	}
	for _, header := range []string{"", "sha1=abc", "sha256=zz", "sha256=" + strings.Repeat("0", 64)} {
		if github.Verify(secret, raw, header) {
			t.Fatal("invalid signature accepted")
		}
	}
	if github.Verify("wrong", raw, signature) || github.Verify(secret, append(raw, ' '), signature) || github.Verify("", raw, signature) {
		t.Fatal("tampering accepted")
	}
}

func TestPatchNewFileLocations(t *testing.T) {
	for _, tc := range []struct {
		name, patch string
		lines       []int
		removed     int
		valid       bool
	}{
		{"fixture", reviewer.DemoPatch, []int{4}, 1, true},
		{"new_file", "@@ -0,0 +1,2 @@\n+one\n+two", []int{1, 2}, 0, true},
		{"two_hunks", "@@ -5 +8 @@\n-old\n+new\n@@ -20,0 +24 @@\n+extra\n\\ No newline at end of file", []int{8, 24}, 1, true},
		{"deletion", "@@ -5 +5,0 @@\n-old", []int{}, 1, true},
		{"truncated", "@@ -1,2 +1,2 @@\n one", nil, 0, false},
		{"extra_lines", "@@ -1 +1 @@\n one\n+unexpected", nil, 0, false},
		{"overlap", "@@ -1 +1 @@\n-a\n+b\n@@ -1 +1 @@\n-c\n+d", nil, 0, false},
		{"no_header", "+one", nil, 0, false},
		{"zero_line", "@@ -0,0 +0 @@\n+bad", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, removed, err := github.ParsePatch(tc.patch)
			if tc.valid && (err != nil || !reflect.DeepEqual(lines, tc.lines) || removed != tc.removed) {
				t.Fatalf("lines=%v removed=%d err=%v", lines, removed, err)
			}
			if !tc.valid && !errors.Is(err, model.ErrDiffLimit) {
				t.Fatalf("expected invalid patch: %v", err)
			}
		})
	}
}

func TestEventsAndIgnoredBranches(t *testing.T) {
	base := map[string]any{"ref": "refs/heads/main", "before": fixture.BaseSHA, "after": fixture.HeadSHA, "repository": map[string]string{"full_name": "acme/demo"}}
	for _, tc := range []struct {
		name, event, key string
		value            any
		reason           string
		bad              bool
	}{
		{"push", "push", "", nil, "", false}, {"ping", "ping", "", nil, "ping", false},
		{"unsupported", "issues", "", nil, "unsupported_event", false},
		{"tag", "push", "ref", "refs/tags/v1", "not_a_branch", false},
		{"delete", "push", "deleted", true, "branch_deleted", false},
		{"created", "push", "before", strings.Repeat("0", 40), "branch_created_no_base", false},
		{"forced", "push", "forced", true, "force_push_not_supported", false},
		{"bad_sha", "push", "after", "../../evil", "", true},
		{"repo_denied", "push", "repository", map[string]string{"full_name": "other/private"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := make(map[string]any)
			for k, v := range base {
				copy[k] = v
			}
			if tc.key != "" {
				copy[tc.key] = tc.value
			}
			raw, _ := json.Marshal(copy)
			s, reason, err := github.Parse(tc.event, "test-id", raw, []string{"acme/demo"})
			if (err != nil) != tc.bad || reason != tc.reason {
				t.Fatalf("source=%+v reason=%s err=%v", s, reason, err)
			}
			if !tc.bad && reason == "" && (s == nil || s.HeadSHA != fixture.HeadSHA) {
				t.Fatal("source lost")
			}
		})
	}
	for _, raw := range []string{"null", "{}{}", "[]", "{bad"} {
		if _, _, err := github.Parse("push", "id", []byte(raw), []string{"acme/demo"}); err == nil {
			t.Fatal("bad JSON accepted")
		}
	}
	pr := `{"action":"synchronize","number":7,"repository":{"full_name":"acme/demo"},"pull_request":{"base":{"sha":"` + fixture.BaseSHA + `"},"head":{"sha":"` + fixture.HeadSHA + `","ref":"feature"}}}`
	s, reason, err := github.Parse("pull_request", "id", []byte(pr), []string{"acme/demo"})
	if err != nil || reason != "" || s.PRNumber != 7 || s.Action != "synchronize" {
		t.Fatalf("PR source=%+v err=%v", s, err)
	}
	for _, action := range []string{"closed", "edited", "labeled"} {
		_, reason, err := github.Parse("pull_request", "id", []byte(strings.Replace(pr, "synchronize", action, 1)), []string{"acme/demo"})
		if err != nil || reason != "unsupported_action" {
			t.Fatal("PR action accepted")
		}
	}
	_, reason, err = github.Parse("pull_request", "id", []byte(strings.Replace(pr, `"base":`, `"draft":true,"base":`, 1)), []string{"acme/demo"})
	if err != nil || reason != "draft_pr" {
		t.Fatal("draft PR accepted")
	}
}

func TestClientSnapshotAndHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-only" || r.Header.Get("X-GitHub-Api-Version") != github.APIVersion || r.URL.Query().Get("page") != "1" {
			t.Error("GitHub headers/query incorrect")
		}
		fixture.GitHubHandler().ServeHTTP(w, r)
	}))
	defer upstream.Close()
	client, err := github.NewClient(upstream.URL, "fake-only", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := client.Fetch(context.Background(), source())
	if err != nil || len(changes.Files) != 1 || len(changes.Skipped) != 1 || !changes.AllowsLocation("divide.go", 4) || changes.AllowsLocation("divide.go", 5) || changes.AllowsLocation("other.go", 4) {
		t.Fatalf("changes=%+v err=%v", changes, err)
	}
}

func TestClientFailureLimitsAndRedirect(t *testing.T) {
	files := make([]map[string]any, 300) // 到达 GitHub 上限就保守拒绝，不能声称完整。
	for i := range files {
		files[i] = map[string]any{"filename": "x"}
	}
	tooMany, _ := json.Marshal(map[string]any{"base_commit": map[string]string{"sha": fixture.BaseSHA}, "merge_base_commit": map[string]string{"sha": fixture.BaseSHA}, "files": files})
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		expected error
	}{
		{"401", 401, "secret body must not leak", model.ErrGitHub}, {"429", 429, "", model.ErrGitHubBusy},
		{"bad_json", 200, "not JSON", model.ErrGitHub}, {"missing_files", 200, `{}`, model.ErrGitHub},
		{"300_files", 200, string(tooMany), model.ErrDiffLimit}, {"body_limit", 200, strings.Repeat("x", 2*1024*1024+1), model.ErrDiffLimit},
		{"redirect", 302, "", model.ErrGitHub},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "http://127.0.0.1:1/must-not-follow")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			client, _ := github.NewClient(upstream.URL, "fake", time.Second)
			_, err := client.Fetch(context.Background(), source())
			if !errors.Is(err, tc.expected) || strings.Contains(err.Error(), "secret body") {
				t.Fatalf("err=%v", err)
			}
		})
	}
	for _, raw := range []string{"http://example.com", "https://user:key@example.com", "https://api.github.com?token=x"} {
		if _, err := github.NewClient(raw, "fake", time.Second); err == nil {
			t.Fatal("unsafe base accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client, _ := github.NewClient("http://127.0.0.1:1", "", time.Second)
	if _, err := client.Fetch(ctx, source()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel lost: %v", err)
	}
}

func TestPRPinsMergeBaseAndPushRejectsDivergence(t *testing.T) {
	merge := strings.Repeat("3", 40)
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		base := fixture.BaseSHA
		if strings.Contains(r.URL.Path, merge+"...") {
			base = merge
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"base_commit": map[string]string{"sha": base}, "merge_base_commit": map[string]string{"sha": merge}, "files": []any{}})
	}))
	defer upstream.Close()
	client, _ := github.NewClient(upstream.URL, "", time.Second)
	pr := source()
	pr.Event = "pull_request"
	pr.Action = "opened"
	pr.PRNumber = 1
	changes, err := client.Fetch(context.Background(), pr)
	if err != nil || calls != 2 || changes.MergeBaseSHA != merge {
		t.Fatalf("calls=%d changes=%+v err=%v", calls, changes, err)
	}
	if _, err := client.Fetch(context.Background(), source()); !errors.Is(err, model.ErrDiffLimit) {
		t.Fatal("divergent push accepted")
	}
}

func TestPostPRReviewInlineAndFallbackOn422(t *testing.T) {
	pr := source()
	pr.Event = "pull_request"
	pr.Action = "opened"
	pr.PRNumber = 7
	report := model.ReviewResult{
		Summary: "发现除零风险",
		Issues: []model.Issue{
			{File: "divide.go", Severity: "high", Line: 4, Message: "b 为 0 时 panic", Suggestion: "先判断 b == 0"},
		},
		Metadata: model.ReviewMetadata{Provider: "openai-compatible", Model: "gpt-4o-mini"},
	}

	t.Run("inline_review_success", func(t *testing.T) {
		var gotPath string
		var payload map[string]any
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.Method + " " + r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&payload)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":1}`)
		}))
		defer upstream.Close()

		client, _ := github.NewClient(upstream.URL, "gh-token", time.Second)
		if err := client.PostPRReview(context.Background(), pr, report); err != nil {
			t.Fatal(err)
		}
		if gotPath != "POST /repos/acme/demo/pulls/7/reviews" || payload["commit_id"] != pr.HeadSHA || payload["event"] != "COMMENT" {
			t.Fatalf("unexpected PR review request: path=%s payload=%+v", gotPath, payload)
		}
	})

	t.Run("fallback_to_issue_comment_on_422", func(t *testing.T) {
		var paths []string
		var fallbackBody string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			if strings.HasSuffix(r.URL.Path, "/reviews") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"line outside diff"}`)
				return
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			fallbackBody = body["body"]
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":2}`)
		}))
		defer upstream.Close()

		client, _ := github.NewClient(upstream.URL, "gh-token", time.Second)
		if err := client.PostPRReview(context.Background(), pr, report); err != nil {
			t.Fatal(err)
		}
		if len(paths) != 2 || paths[1] != "POST /repos/acme/demo/issues/7/comments" || !strings.Contains(fallbackBody, "divide.go:4") {
			t.Fatalf("fallback failed: paths=%v body=%s", paths, fallbackBody)
		}
	})

	t.Run("task_writeback_skips_stale_head_and_deduplicates", func(t *testing.T) {
		currentHead := pr.HeadSHA
		postedBodies := []string{}
		postCount := 0
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method + " " + r.URL.Path {
			case "GET /repos/acme/demo/pulls/7":
				_ = json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": currentHead}})
			case "GET /repos/acme/demo/pulls/7/reviews":
				items := make([]map[string]string, 0, len(postedBodies))
				for _, b := range postedBodies {
					items = append(items, map[string]string{"body": b})
				}
				_ = json.NewEncoder(w).Encode(items)
			case "GET /repos/acme/demo/issues/7/comments":
				_, _ = io.WriteString(w, "[]")
			case "POST /repos/acme/demo/pulls/7/reviews":
				postCount++
				var req struct {
					Body string `json:"body"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				postedBodies = append(postedBodies, req.Body)
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":3}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		client, _ := github.NewClient(upstream.URL, "gh-token", time.Second)
		// 1. 首次提交成功，且正文携带任务去重标记。
		if err := client.PostPRReviewForTask(context.Background(), "task-wb-1", pr, report); err != nil {
			t.Fatal(err)
		}
		if postCount != 1 || !strings.Contains(postedBodies[0], github.ReviewMarker("task-wb-1", pr.HeadSHA)) {
			t.Fatalf("postCount=%d body=%q", postCount, postedBodies)
		}
		// 2. 重试同一任务时检测到既有标记，直接幂等跳过不重复发评。
		if err := client.PostPRReviewForTask(context.Background(), "task-wb-1", pr, report); err != nil {
			t.Fatal(err)
		}
		if postCount != 1 {
			t.Fatalf("duplicate review posted: count=%d", postCount)
		}
		// 3. PR 已推进到新提交时返回 ErrPRHeadStale 且不发评论。
		currentHead = strings.Repeat("9", 40)
		if err := client.PostPRReviewForTask(context.Background(), "task-wb-2", pr, report); !errors.Is(err, model.ErrPRHeadStale) {
			t.Fatalf("expected ErrPRHeadStale, got %v", err)
		}
		if postCount != 1 {
			t.Fatalf("stale review posted: count=%d", postCount)
		}
	})

	t.Run("dedup_marker_found_on_page_2", func(t *testing.T) {
		marker := github.ReviewMarker("task-page-2", pr.HeadSHA)
		postCount := 0
		commentPages := 0
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method + " " + r.URL.Path {
			case "GET /repos/acme/demo/pulls/7":
				_ = json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": pr.HeadSHA}})
			case "GET /repos/acme/demo/pulls/7/reviews":
				_, _ = io.WriteString(w, "[]")
			case "GET /repos/acme/demo/issues/7/comments":
				commentPages++
				if r.URL.Query().Get("page") == "1" {
					items := make([]map[string]string, 100)
					for i := range items {
						items[i] = map[string]string{"body": "old discussion"}
					}
					_ = json.NewEncoder(w).Encode(items)
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]string{{"body": "summary\n" + marker}})
			case "POST /repos/acme/demo/pulls/7/reviews":
				postCount++
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		client, _ := github.NewClient(upstream.URL, "gh-token", time.Second)
		if err := client.PostPRReviewForTask(context.Background(), "task-page-2", pr, report); err != nil {
			t.Fatal(err)
		}
		if commentPages != 2 || postCount != 0 {
			t.Fatalf("expected page 2 marker dedup: pages=%d posts=%d", commentPages, postCount)
		}
	})

	t.Run("422_fallback_rechecks_head_and_skips_stale_issue_comment", func(t *testing.T) {
		headChecks := 0
		fallbackPosts := 0
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method + " " + r.URL.Path {
			case "GET /repos/acme/demo/pulls/7":
				headChecks++
				sha := pr.HeadSHA
				if headChecks >= 2 {
					sha = strings.Repeat("c", 40) // 行内评论遇 422 前 PR 已推进到新提交
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": sha}})
			case "GET /repos/acme/demo/pulls/7/reviews", "GET /repos/acme/demo/issues/7/comments":
				_, _ = io.WriteString(w, "[]")
			case "POST /repos/acme/demo/pulls/7/reviews":
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"commit changed"}`)
			case "POST /repos/acme/demo/issues/7/comments":
				fallbackPosts++
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		client, _ := github.NewClient(upstream.URL, "gh-token", time.Second)
		err := client.PostPRReviewForTask(context.Background(), "task-422-stale", pr, report)
		if !errors.Is(err, model.ErrPRHeadStale) || headChecks != 2 || fallbackPosts != 0 {
			t.Fatalf("expected ErrPRHeadStale without fallback post: err=%v headChecks=%d fallbackPosts=%d", err, headChecks, fallbackPosts)
		}
	})
}
