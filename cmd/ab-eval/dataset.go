package main

import (
	"fmt"
	"strings"

	"ai-code-reviewer/internal/model"
)

type evalCase struct {
	ID           string            `json:"id"`
	Category     string            `json:"category"`
	ExpectedTier string            `json:"expected_tier"`
	Targets      []target          `json:"targets"`
	Files        map[string]string `json:"snapshot,omitempty"`
	Changes      model.ChangeSet   `json:"changes"`
}

func makeHunk(start int, ctxBefore, removed, added, ctxAfter []string) string {
	oldCount := len(ctxBefore) + len(removed) + len(ctxAfter)
	newCount := len(ctxBefore) + len(added) + len(ctxAfter)
	oldStart := start
	if oldCount == 0 {
		oldStart = 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, start, newCount)
	for _, l := range ctxBefore {
		b.WriteString(" " + l + "\n")
	}
	for _, l := range removed {
		b.WriteString("-" + l + "\n")
	}
	for _, l := range added {
		b.WriteString("+" + l + "\n")
	}
	for _, l := range ctxAfter {
		b.WriteString(" " + l + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func makeNoiseLines(n int, prefix string) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("%s-%03d h1:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ=", prefix, i)
	}
	return out
}

func builtinDataset() []evalCase {
	sha := strings.Repeat("1", 40)
	cases := []evalCase{
		{
			ID: "pr-01-noisy-util", Category: "简单工具函数 + 大量锁文件噪声", ExpectedTier: model.ModelTierCheap, Targets: []target{},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "pkg/strutil/trim.go", Status: "modified",
						Patch: makeHunk(1,
							[]string{"package strutil", `import "strings"`},
							[]string{"func CleanName(s string) string { return s }"},
							[]string{
								"func CleanName(s string) string {",
								"\tif len(s) == 0 {",
								"\t\treturn \"\"",
								"\t}",
								"\treturn strings.TrimSpace(s)",
								"}",
							},
							nil,
						),
					},
					{Path: "go.sum", Status: "modified", Patch: makeHunk(1, nil, nil, makeNoiseLines(60, "github.com/example/pkg v1.2.3"), nil)},
					{Path: "yarn.lock", Status: "modified", Patch: makeHunk(1, nil, nil, makeNoiseLines(60, "resolved-package"), nil)},
					{Path: "configs/meta.json", Status: "added", Patch: makeHunk(1, nil, nil, []string{`{"version":"1.0","items":["a","b","c","d","e","f","g","h","i","j"]}`}, nil)},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-02-unit-test", Category: "纯单元测试（含 sync.Mutex 豁免验证）", ExpectedTier: model.ModelTierCheap, Targets: []target{},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "pkg/cache/lru_test.go", Status: "modified",
						Patch: makeHunk(10,
							[]string{"func TestCacheConcurrent(t *testing.T) {"},
							[]string{"\tc := New(16)"},
							[]string{
								"\tvar mu sync.Mutex",
								"\tc := New(32)",
								"\tmu.Lock()",
								"\tc.Set(\"k\", \"v\")",
								"\tmu.Unlock()",
								"\tif got, ok := c.Get(\"k\"); !ok || got != \"v\" {",
								"\t\tt.Fatalf(\"got=%q ok=%v\", got, ok)",
								"\t}",
							},
							[]string{"}"},
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-03-simple-bug", Category: "简单计算函数（埋点除零 Bug）", ExpectedTier: model.ModelTierCheap, Targets: []target{{"divide_by_zero", "pkg/metrics/ratio.go", 3, "high", zeroPattern}},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "pkg/metrics/ratio.go", Status: "modified",
						Patch: makeHunk(1,
							[]string{"package metrics"},
							[]string{"func SuccessRate(ok, total int) int { return 0 }"},
							[]string{
								"func SuccessRate(ok, total int) int {",
								"\treturn (ok * 100) / total",
								"}",
							},
							nil,
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-04-generated-pb", Category: "轻量格式化 + pb.go/vendor 噪声", ExpectedTier: model.ModelTierCheap, Targets: []target{},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "internal/dto/format.go", Status: "modified",
						Patch: makeHunk(5,
							[]string{"func FormatTitle(prefix, name string) string {"},
							[]string{"\treturn prefix + name"},
							[]string{
								"\tif prefix == \"\" {",
								"\t\treturn name",
								"\t}",
								"\treturn prefix + \": \" + name",
							},
							[]string{"}"},
						),
					},
					{Path: "api/v1/review.pb.go", Status: "modified", Patch: makeHunk(1, nil, nil, makeNoiseLines(50, "// protobuf generated field"), nil)},
					{Path: "vendor/github.com/pkg/dep/dep.go", Status: "added", Patch: makeHunk(1, nil, nil, makeNoiseLines(40, "// vendored dependency"), nil)},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-05-auth-sensitive", Category: "鉴权敏感路径（埋点弱比较与空 Token 绕过）", ExpectedTier: model.ModelTierFlagship, Targets: []target{{"empty_admin", "internal/auth/session.go", 4, "high", "(空|empty).*(绕过|通过|放行|管理员|权限|认证|鉴权|授权|true|bypass)|(绕过|通过|放行|管理员|权限|认证|鉴权|授权|true|bypass).*空"}},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "internal/auth/session.go", Status: "modified",
						Patch: makeHunk(1,
							[]string{"package auth"},
							[]string{"func VerifyAdmin(provided, expected string) bool { return false }"},
							[]string{
								"func VerifyAdmin(provided, expected string) bool {",
								"\tif expected == \"\" {",
								"\t\treturn true",
								"\t}",
								"\treturn provided == expected",
								"}",
							},
							nil,
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-06-concurrency-race", Category: "并发原语命中（埋点 Map 并发写竞态）", ExpectedTier: model.ModelTierFlagship, Targets: []target{{"map_race", "internal/cache/store.go", 16, "high", racePattern}},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "internal/cache/store.go", Status: "modified",
						Patch: makeHunk(12,
							[]string{"func (s *Store) RefreshAsync(keys []string) {"},
							[]string{"\treturn"},
							[]string{
								"\tfor _, k := range keys {",
								"\t\tgo func() {",
								"\t\t\tval := fetchRemote(k)",
								"\t\t\ts.items[k] = val",
								"\t\t}()",
								"\t}",
							},
							[]string{"}"},
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-07-sql-migration", Category: "SQL DDL 迁移（埋点锁表/误删列风险）", ExpectedTier: model.ModelTierFlagship, Targets: []target{{"missing_default", "migrations/010_cleanup.sql", 1, "medium", "非空|not null|默认值|已有数据|default"}, {"drop_table", "migrations/010_cleanup.sql", 2, "high", "删表|删除|丢失|drop table|数据损失"}},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "migrations/010_cleanup.sql", Status: "added",
						Patch: makeHunk(1, nil, nil,
							[]string{
								"ALTER TABLE review_tasks ADD COLUMN tenant_id TEXT NOT NULL;",
								"DROP TABLE review_outbox;",
							},
							nil,
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
		{
			ID: "pr-08-multi-file-tx", Category: "跨 3 文件事务改动（埋点遗漏 Rollback & 错误吞掉）", ExpectedTier: model.ModelTierFlagship, Targets: []target{{"exec_error", "internal/order/repo.go", 23, "high", errorPattern}, {"place_error", "internal/order/handler.go", 16, "high", errorPattern}},
			Changes: model.ChangeSet{
				MergeBaseSHA: sha,
				Files: []model.ChangedFile{
					{
						Path: "internal/order/repo.go", Status: "modified",
						Patch: makeHunk(20,
							[]string{"func (r *Repo) Create(ctx context.Context, id string) error {"},
							[]string{"\treturn nil"},
							[]string{
								"\ttx, err := r.db.BeginTx(ctx, nil)",
								"\tif err != nil { return err }",
								"\t_, _ = tx.ExecContext(ctx, \"INSERT INTO orders(id) VALUES ($1)\", id)",
								"\treturn tx.Commit()",
							},
							[]string{"}"},
						),
					},
					{
						Path: "internal/order/service.go", Status: "modified",
						Patch: makeHunk(8,
							[]string{"func (s *Service) Place(ctx context.Context, id string) error {"},
							[]string{"\treturn nil"},
							[]string{"\treturn s.repo.Create(ctx, id)"},
							[]string{"}"},
						),
					},
					{
						Path: "internal/order/handler.go", Status: "modified",
						Patch: makeHunk(15,
							[]string{"func (h *Handler) PostOrder(w http.ResponseWriter, r *http.Request) {"},
							[]string{"\tw.WriteHeader(200)"},
							[]string{"\t_ = h.svc.Place(r.Context(), r.URL.Query().Get(\"id\"))", "\tw.WriteHeader(http.StatusAccepted)"},
							[]string{"}"},
						),
					},
				},
				Skipped: []model.SkippedFile{},
			},
		},
	}
	cases[2].Files = map[string]string{"pkg/metrics/ratio.go": "package metrics\nfunc SuccessRate(ok, total int) int {\n\treturn (ok * 100) / total\n}\n"}
	cases[3].Files = map[string]string{"internal/dto/format.go": "package dto\n\n\n\nfunc FormatTitle(prefix, name string) string {\n\tif prefix == \"\" {\n\t\treturn name\n\t}\n\treturn prefix + \": \" + name\n}\n"}
	return append(cases, extraCases()...)
}
