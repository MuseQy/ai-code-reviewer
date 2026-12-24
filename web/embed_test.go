package web_test

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"ai-code-reviewer/web"
)

// The page can still return HTTP 200 when CSP silently blocks its UI.
// Verify the header against the exact HTML a browser receives.
func TestDashboardEmbeddedContentPolicy(t *testing.T) {
	w := httptest.NewRecorder()
	web.ServeIndex(w, httptest.NewRequest("GET", "/ui", nil))
	policy := w.Header().Get("Content-Security-Policy")
	directives := make(map[string]string)
	for _, entry := range strings.Split(policy, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(entry), " ")
		directives[name] = value
	}
	page := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(w.Body.String())
	for _, tag := range []string{"script", "style"} {
		blocks := regexp.MustCompile("(?s)<"+tag+">(.*?)</"+tag+">").FindAllStringSubmatch(page, -1)
		if len(blocks) != 1 {
			t.Fatalf("expected one embedded %s, got %d", tag, len(blocks))
		}
		hash := sha256.Sum256([]byte(blocks[0][1]))
		want := "'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'"
		if directives[tag+"-src"] != want {
			t.Errorf("%s policy does not match the served bytes", tag)
		}
	}
	for directive, want := range map[string]string{
		"default-src": "'none'", "connect-src": "'self'", "frame-ancestors": "'none'",
		"base-uri": "'none'", "form-action": "'none'",
	} {
		if directives[directive] != want {
			t.Errorf("%s = %q, want %q", directive, directives[directive], want)
		}
	}
	for _, snippet := range []string{"task.writeback_status === 'pending'", "headers.set('Authorization', 'Bearer ' + adminToken)"} {
		if !strings.Contains(page, snippet) {
			t.Errorf("embedded UI missing expected logic: %q", snippet)
		}
	}
}
