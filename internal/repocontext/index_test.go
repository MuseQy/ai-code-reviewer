package repocontext

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"ai-code-reviewer/internal/model"
)

func TestGoRelationsPhysicalLinesAndDeterministicRanking(t *testing.T) {
	files := map[string]string{
		"app/a.go": `package app
import db "example.org/team/internal/data"
//line fake.go:700
func (s *Service) Handle(id int) int {
 return s.check(id) + db.Find(id)
}`,
		"app/b.go": `package app
type Service struct{}
func (s *Service) check(id int) int { return id }
func (s *Service) Retry(id int) int { return s.Handle(id) }`,
		"internal/data/db.go": `package data
func Find(id int) int { return id + 1 }`,
		"other/db.go":   "package other\nfunc Find(id int) int { return 10 }",
		"app/broken.go": "not go", "vendor/example/lib.go": "package app",
		"app/types.pb.go": "package app", "../bad.go": "package app", ".cache/a.go": "package app",
	}
	changes := &model.ChangeSet{Files: []model.ChangedFile{{Path: "app/a.go", Patch: "@@ -5 +5 @@\n- return 1\n+ return s.check(id) + db.Find(id)", AddedLines: []int{5}}}}
	var previous []model.CodeSnippet
	for range 8 {
		idx, err := Build(context.Background(), Snapshot{Files: files})
		if err != nil || idx.FileCount() != 4 {
			t.Fatal(err, idx.FileCount())
		}
		got := idx.Candidates(changes)
		if len(got) != 5 || got[0].Symbol != "Service.check" || got[1].Path != "internal/data/db.go" || got[2].Reason != "caller" || got[2].Symbol != "Service.Retry" || got[3].Start != 4 || got[4].Symbol != "Service" {
			t.Fatalf("unexpected selection: %+v", got)
		}
		if previous != nil && !reflect.DeepEqual(previous, got) {
			t.Fatal("unstable order")
		}
		previous = got
	}
	files["app/a.go"] = strings.ReplaceAll(files["app/a.go"], "db.Find(id)", "db.Find(1)")
	idx, _ := Build(context.Background(), Snapshot{Files: files})
	if len(idx.Candidates(changes)) != 0 {
		t.Fatal("mismatched source selected")
	}
}

func TestAmbiguousAndAlreadyVisibleDefinitions(t *testing.T) {
	idx, err := Build(context.Background(), Snapshot{Files: map[string]string{
		"a.go": "package a\nfunc call() int { return get() }",
		"b.go": "package a\nfunc get() int { return 1 }",
		"c.go": "package a\nfunc get() int { return 2 }",
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := idx.Candidates(&model.ChangeSet{Files: []model.ChangedFile{{Path: "a.go", Patch: "@@ -2 +2 @@\n-before\n+func call() int { return get() }", AddedLines: []int{2}}}})
	if len(got) != 0 {
		t.Fatal(got)
	}
}

func TestASTStructFieldInterfaceLocalsPkgMismatchAndSymbols(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{
		"root.go": "package rootlib\nconst RootVer = 1\n",
		"pkg/str-util/trim.go": `package strutil
// Clean trims whitespace.
func Clean(s string) string { return s }
var DefaultA, DefaultB = "a", "b"
`,
		"internal/repository/postgres.go": `package repository
type PostgresRepository struct{}
func NewPostgres() *PostgresRepository { return &PostgresRepository{} }
func (p *PostgresRepository) Complete(ctx string, id string, report string) error { return nil }
`,
		"internal/service/review.go": `package service
import (
	"example.com/proj"
	"example.com/proj/pkg/str-util"
	"example.com/proj/internal/repository"
)
type Repository interface {
	Complete(ctx string, id string, report string) error
}
type Service struct {
	repo Repository
}
func (s *Service) Process(ctx, id string) error {
	_ = rootlib.RootVer
	_ = strutil.Clean(id)
	_ = strutil.DefaultB
	return s.repo.Complete(ctx, id, "ok")
}
func DirectCall() error {
	p := repository.NewPostgres()
	return p.Complete("c", "1", "r")
}
`,
		"internal/same/close.go": `package same
func Close() {}
type S struct{}
func (s *S) Close() {}
`,
	}
	idx, err := Build(ctx, Snapshot{Files: files, ModulePath: "example.com/proj"})
	if err != nil {
		t.Fatal(err)
	}
	// 1. 验证接口字段调用 s.repo.Complete 与局部变量构造调用 p.Complete 都能反查到调用方。
	refs := idx.Query(ctx, "find_references", "internal/repository/postgres.go", "Complete")
	if len(refs) < 2 {
		t.Fatalf("expected >=2 references (interface field + local var), got %+v", refs)
	}
	// 2. 验证仓库根包与目录名≠包名（pkg/str-util -> strutil）均可解析引用。
	if len(idx.Query(ctx, "find_references", "root.go", "RootVer")) != 1 {
		t.Fatal("root package reference missed")
	}
	if len(idx.Query(ctx, "find_references", "pkg/str-util/trim.go", "Clean")) != 1 {
		t.Fatal("mismatched dir/package name reference missed")
	}
	// 3. 验证多变量 ValueSpec 的第二个符号 DefaultB 可被 get_symbol 与 find_references 命中。
	if len(idx.Query(ctx, "find_references", "pkg/str-util/trim.go", "DefaultB")) != 1 {
		t.Fatal("multi-var second symbol reference missed")
	}
	if hits := idx.Query(ctx, "get_symbol", "", "DefaultB"); len(hits) != 1 || !strings.Contains(hits[0].Text, "DefaultB") {
		t.Fatalf("get_symbol DefaultB failed: %+v", hits)
	}
	if hits := idx.Query(ctx, "get_symbol", "", "Service"); len(hits) != 1 || !strings.Contains(hits[0].Text, "type Service struct") {
		t.Fatalf("get_symbol struct failed: %+v", hits)
	}
	// 4. 验证同名方法 func (s *S) Close() 不会误指向包级 func Close()。
	if closeRefs := idx.Query(ctx, "find_references", "internal/same/close.go", "Close"); len(closeRefs) != 0 {
		t.Fatalf("method name falsely linked to package func: %+v", closeRefs)
	}
}

func TestRealProjectCompleteCallChain(t *testing.T) {
	// 直接模拟本项目 internal/repository/postgres.go -> internal/service/review.go 的真实调用链验收。
	ctx := context.Background()
	idx, err := Build(ctx, Snapshot{
		ModulePath: "ai-code-reviewer",
		Files: map[string]string{
			"internal/repository/postgres.go": `package repository
import "context"
type PostgresRepository struct{}
func (p *PostgresRepository) Complete(ctx context.Context, id string, report string) error { return nil }
`,
			"internal/service/review.go": `package service
import "context"
type Repository interface {
	Complete(context.Context, string, string) error
}
type Service struct { repo Repository }
func (s *Service) Process(ctx context.Context, id string) error {
	return s.repo.Complete(ctx, id, "report")
}
`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	changes := &model.ChangeSet{Files: []model.ChangedFile{{
		Path:       "internal/repository/postgres.go",
		Patch:      "@@ -4 +4 @@\n-func (p *PostgresRepository) Complete(ctx context.Context, id string, report string) error { return nil }\n+func (p *PostgresRepository) Complete(ctx context.Context, id string, report string) error { return nil }",
		AddedLines: []int{4},
	}}}
	cands := idx.Candidates(changes)
	foundCaller := false
	for _, c := range cands {
		if c.Path == "internal/service/review.go" && c.Symbol == "Service.Process" && c.Reason == "caller" {
			foundCaller = true
		}
	}
	if !foundCaller {
		t.Fatalf("expected Service.Process as caller of PostgresRepository.Complete, got %+v", cands)
	}
}
