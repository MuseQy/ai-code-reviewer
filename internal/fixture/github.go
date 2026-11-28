// Package fixture 提供明确标注的假 GitHub，只用于本地演示和自动化测试。
package fixture

import (
	"encoding/json" // 假响应仍走真实 HTTP JSON 协议。
	"net/http"      // 本地 API Handler。
	"strings"       // 构造固定的 40 位提交标识。

	"ai-code-reviewer/internal/reviewer"
)

var BaseSHA = strings.Repeat("1", 40) // 仅作为测试标识，不是真实 GitHub 提交。
var HeadSHA = strings.Repeat("2", 40)

// GitHubHandler 仅返回一份两文件变更：divide.go 的新增第 4 行，以及未提供 patch 的图片。
func GitHubHandler() http.Handler {
	mux := http.NewServeMux()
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
	return mux
}
