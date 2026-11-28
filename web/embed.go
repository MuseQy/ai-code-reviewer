// Package web serves the HTML compiled into the management server.
package web

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"net/http"
	"strings"
	"time"
)

//go:embed index.html
var indexHTML string

var pagePolicy = "default-src 'none'; script-src " + blockHash("script") + "; style-src " + blockHash("style") +
	"; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// The embedded page has one static script and one stylesheet. Browsers hash their
// text after normalizing HTML newlines, including on Windows checkouts.
func blockHash(tag string) string {
	_, tail, open := strings.Cut(indexHTML, "<"+tag+">")
	body, _, closeTag := strings.Cut(tail, "</"+tag+">")
	if !open || !closeTag {
		return "'none'"
	}
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	sum := sha256.Sum256([]byte(body))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

func ServeIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", pagePolicy)
	http.ServeContent(w, r, "index.html", time.Time{}, strings.NewReader(indexHTML))
}
