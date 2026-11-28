package fixture

import (
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"encoding/json"
	"net/http"
)

// TokenGitHubHandler 把离线实验样本装成 Compare API，以便完整 Webhook 演示用同一份数据。
func TokenGitHubHandler(changes model.ChangeSet) (http.Handler, error) {
	files := []map[string]any{}
	for _, f := range changes.Files {
		added, removed, err := github.ParsePatch(f.Patch)
		if err != nil {
			return nil, err
		}
		files = append(files, map[string]any{"filename": f.Path, "status": f.Status, "patch": f.Patch, "additions": len(added), "deletions": removed})
	}
	for _, f := range changes.Skipped {
		files = append(files, map[string]any{"filename": f.Path, "status": "modified", "additions": 0, "deletions": 0})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/demo/compare/"+BaseSHA+"..."+HeadSHA, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"base_commit": map[string]string{"sha": BaseSHA}, "merge_base_commit": map[string]string{"sha": BaseSHA}, "files": files})
	})
	return mux, nil
}
