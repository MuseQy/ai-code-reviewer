// Package fixture 提供明确标注的假 GitHub，只用于本地演示和自动化测试。
package fixture

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"ai-code-reviewer/internal/reviewer"
)

var BaseSHA = strings.Repeat("1", 40) // 仅作为测试标识，不是真实 GitHub 提交。
var HeadSHA = strings.Repeat("2", 40)

// GitHubHandler 仅返回一份两文件变更：divide.go 的新增第 4 行，以及未提供 patch 的图片。
func GitHubHandler() http.Handler {
	mux := http.NewServeMux()
	registerSnapshot(mux)
	mux.HandleFunc("GET /repos/acme/demo/compare/"+BaseSHA+"..."+HeadSHA, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"base_commit": map[string]string{"sha": BaseSHA}, "merge_base_commit": map[string]string{"sha": BaseSHA},
			"files": []map[string]any{
				{"filename": "divide.go", "status": "modified", "patch": reviewer.DemoPatch, "additions": 1, "deletions": 1},
				{"filename": "logo.png", "status": "modified", "additions": 0, "deletions": 0},
			},
		}) // 忽略的是写回错误；演示客户端断开不需要再写第二份错误响应。
	})
	mux.HandleFunc("GET /repos/acme/demo/pulls/7", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "head": map[string]string{"sha": HeadSHA}})
	})
	mux.HandleFunc("GET /repos/acme/demo/pulls/7/reviews", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /repos/acme/demo/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	})
	return mux
}

// 供本机 Worker 和测试读取同一份提交。调用方位于 Diff 之外。
func registerSnapshot(mux *http.ServeMux) {
	const root = "GET /repos/acme/demo/git/"
	tree := strings.Repeat("3", 40)
	mux.HandleFunc(root+"commits/"+HeadSHA, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"sha": HeadSHA, "tree": map[string]string{"sha": tree}})
	})
	var entries []map[string]any
	for name, content := range map[string]string{
		"divide.go": "package demo\n\nfunc divide(a, b int) int {\n    return a / b\n}\n",
		"stats.go":  "package demo\n\nfunc Average(sum, count int) int { return divide(sum, count) }\n",
	} {
		id := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(content), content))))
		entries = append(entries, map[string]any{"type": "blob", "mode": "100644", "size": len(content), "sha": id, "path": name})
		mux.HandleFunc(root+"blobs/"+id, func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"sha": id, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
		})
	}
	mux.HandleFunc(root+"trees/"+tree, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"sha": tree, "truncated": false, "tree": entries})
	})
}
