package reviewer_test

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 有计费事实但无可用报告，是 Token 统计最容易遗漏的情况。
func TestInvalidReportsStillExposeKnownUsage(t *testing.T) {
	for _, scenario := range []struct{ content, finish string }{{"invalid JSON", "stop"}, {validReport, "length"}, {`{"summary":"x","issues":[{"file":"other.go","line":99,"severity":"high","message":"x","suggestion":"x"}]}`, "stop"}} {
		t.Run(scenario.finish+scenario.content[:3], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(completion(scenario.content, scenario.finish)))
			}))
			defer server.Close()
			engine, err := reviewer.NewCompatible(options(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			res, err := engine.Review(context.Background(), model.ReviewInput{Code: "x"})
			if !errors.Is(err, model.ErrInvalidResult) || res.Metadata.Usage == nil || res.Metadata.Usage.TotalTokens != 42 {
				t.Fatalf("err=%v metadata=%+v", err, res.Metadata)
			}
		})
	}
}

func TestOverflowingUsageIsRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Replace(completion(validReport, "stop"), `"total_tokens":42`, `"total_tokens":9223372036854775807`, 1)))
	}))
	defer server.Close()
	engine, err := reviewer.NewCompatible(options(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	res, err := engine.Review(context.Background(), model.ReviewInput{Code: "a\nb"})
	if !errors.Is(err, model.ErrInvalidResult) || res.Metadata.Usage != nil {
		t.Fatal("overflowing usage accepted", err)
	}
}
