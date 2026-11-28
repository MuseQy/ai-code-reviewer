// Package integration_test 使用真实 PostgreSQL；未设置 TEST_DATABASE_URL 时明确跳过。
package integration_test

import (
	"context"           // 所有测试网络/数据库操作都设超时。
	"crypto/rand"       // 生成独立 schema 名，避免污染其他测试。
	"database/sql"      // 连接池类型。
	"encoding/hex"      // 随机字节生成安全名字。
	"encoding/json"     // 比较创建与查询的完整 JSON。
	"errors"            // 断言具体业务错误类别。
	"io"                // 读取响应体、丢弃日志。
	"log"               // 构造测试 HTTP 服务。
	"net/http"          // 真实客户端请求。
	"net/http/httptest" // 本机假供应商与应用服务。
	"net/url"           // 给测试连接串增加 search_path。
	"os"                // 只读取专用测试变量，不读取生产 DATABASE_URL。
	"strings"           // 验证测试数据库名并生成请求。
	"sync"              // 等待并发操作完成。
	"sync/atomic"       // 无竞争地统计成功领取次数、模型调用次数。
	"testing"           // 测试入口。
	"time"              // 上下文和数据库超时。

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/migrations"
	"github.com/jackc/pgx/v5" // Identifier.Sanitize 正确引用 schema 标识符。
)

// isolatedDB 仅创建并清理自己随机命名的 schema；绝不 TRUNCATE/DROP 用户已有业务表。
func isolatedDB(t *testing.T) (*sql.DB, database.Options) {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("未设置 TEST_DATABASE_URL，跳过真实 PostgreSQL 验证；普通单元测试不证明持久化")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Path != "/ai_code_reviewer_test" {
		t.Fatal("TEST_DATABASE_URL 必须指向专用测试库 ai_code_reviewer_test")
	}
	options := database.Options{URL: raw, MaxOpen: 5, MaxIdle: 2, MaxLifetime: time.Minute, Timeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := database.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() }) // Cleanup 后注册先执行，确保最后才关闭 admin。
	bytes := make([]byte, 8)
	if _, err := rand.Read(bytes); err != nil {
		t.Fatal(err)
	}
	name := "reviewer_test_" + hex.EncodeToString(bytes) // 名字完全由测试程序生成。
	identifier := pgx.Identifier{name}.Sanitize()        // SQL 标识符不能用 $1 占位，必须安全引用。
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Error(database.SafeError("cleanup test schema", err))
		}
	}) // 只删除本函数刚刚创建的随机 schema。
	query := parsed.Query()
	query.Set("search_path", name)
	parsed.RawQuery = query.Encode()
	options.URL = parsed.String() // 后续所有测试表都进入独立 schema。
	db, err := database.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) // 在删除 schema 前先关闭业务测试池。
	return db, options
}

func mustMigrate(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := migrations.Up(ctx, db); err != nil {
		t.Fatal(err)
	}
}

func TestPostgreSQLMigrationsAndRepository(t *testing.T) {
	db, options := isolatedDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := migrations.Check(ctx, db); err == nil {
		t.Fatal("missing schema accepted")
	}
	var wg sync.WaitGroup
	migrationErrors := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); migrationErrors <- migrations.Up(ctx, db) }()
	}
	wg.Wait()
	close(migrationErrors)
	for err := range migrationErrors {
		if err != nil {
			t.Fatal(err)
		}
	} // 真实测试两个迁移者争同一把事务锁。
	if err := migrations.Check(ctx, db); err != nil {
		t.Fatal(err)
	}
	mustMigrate(t, db) // 第三次执行也应安全跳过。
	repo := repository.NewPostgres(db, 5*time.Second)
	task := model.Review{ID: "review-persistence", Language: "go", Code: "\t中文 '; DROP TABLE review_tasks; --\n", Repo: "acme/demo", File: "demo.go"}
	if err := repo.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateTask(ctx, task); !errors.Is(err, model.ErrAlreadyExists) {
		t.Fatalf("duplicate err=%v", err)
	}
	if _, err := repo.GetByID(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing err=%v", err)
	}
	pending, err := repo.GetByID(ctx, task.ID)
	if err != nil || pending.Code != task.Code || pending.Status != model.StatusPending || pending.Result != nil {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	var won atomic.Int32
	claimErrors := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := repo.Start(ctx, task.ID)
			if err == nil {
				won.Add(1)
			} else if !errors.Is(err, model.ErrStateConflict) {
				claimErrors <- err
			}
		}()
	}
	wg.Wait()
	close(claimErrors)
	for err := range claimErrors {
		t.Error(err)
	}
	if won.Load() != 1 {
		t.Fatalf("claim winners=%d", won.Load())
	}
	report := model.ReviewResult{Summary: "中文结果", Issues: []model.Issue{
		{Severity: "high", Line: 1, Message: "first", Suggestion: "fix first"},
		{Severity: "low", Line: 2, Message: "second", Suggestion: "fix second"},
	}, Metadata: model.ReviewMetadata{Provider: "test", Model: "local", PromptVersion: "v1", Usage: &model.TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}}}
	if err := repo.Complete(ctx, task.ID, report); err != nil {
		t.Fatal(err)
	}
	if err := repo.Complete(ctx, task.ID, report); !errors.Is(err, model.ErrStateConflict) {
		t.Fatalf("duplicate completion=%v", err)
	}
	if err := repo.Fail(ctx, task.ID, model.Failure{Code: "late", Message: "old worker"}); !errors.Is(err, model.ErrStateConflict) {
		t.Fatalf("late failure=%v", err)
	}
	stored, err := repo.GetByID(ctx, task.ID)
	if err != nil || stored.Result == nil || len(stored.Result.Issues) != 2 || stored.Result.Issues[0].Message != "first" || stored.Result.Metadata.Usage.TotalTokens != 30 {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	} // 真正关闭原池，随后创建完全独立的池。
	reopened, err := database.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	secondRepo := repository.NewPostgres(reopened, 5*time.Second)
	fetched, err := secondRepo.GetByID(ctx, task.ID)
	before, _ := json.Marshal(stored)
	after, _ := json.Marshal(fetched)
	if err != nil || string(before) != string(after) {
		t.Fatalf("reopen lost/changed record: err=%v", err)
	}
	t.Log("真实 PostgreSQL：重复/并发迁移、输入原样存储、并发领取、终态保护、问题顺序、Token 用量、关闭重连后完整查询均通过")
}

func TestPostgreSQLRollbackAndPagination(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 5*time.Second)
	bad := model.Review{ID: "rollback", Language: "go", Code: "a\nb"}
	if err := repo.CreateTask(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if err := repo.Start(ctx, bad.ID); err != nil {
		t.Fatal(err)
	}
	report := model.ReviewResult{Summary: "rollback proof", Metadata: model.ReviewMetadata{Provider: "test"}, Issues: []model.Issue{
		{Severity: "low", Line: 1, Message: "valid first insert", Suggestion: "ok"},
		{Severity: "invalid", Line: 2, Message: "must violate SQL CHECK", Suggestion: "ok"},
	}}
	if err := repo.Complete(ctx, bad.ID, report); !errors.Is(err, model.ErrPersistence) {
		t.Fatalf("want constraint failure, got %v", err)
	}
	saved, err := repo.GetByID(ctx, bad.ID)
	if err != nil || saved.Status != model.StatusRunning || saved.Result != nil {
		t.Fatalf("partial completion leaked: %+v err=%v", saved, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_results)+(SELECT count(*) FROM review_issues)`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial data count=%d err=%v", count, err)
	}
	if err := repo.Fail(ctx, bad.ID, model.Failure{Code: "test_failure", Message: "safe"}); err != nil {
		t.Fatal(err)
	}
	svc := service.New(repo, reviewer.NewDemo(), 5*time.Second)
	for i := 0; i < 3; i++ {
		done, err := svc.Create(ctx, model.ReviewInput{Code: "not a fixture"})
		if err != nil {
			t.Fatal(err)
		}
		if done.Result.Metadata.Usage != nil || done.Result.Issues == nil || len(done.Result.Issues) != 0 {
			t.Fatal("NULL usage or empty [] lost")
		}
	}
	first, err := svc.List(ctx, model.ListOptions{Status: model.StatusCompleted, Limit: 2})
	if err != nil || len(first.Items) != 2 || !first.HasMore {
		t.Fatalf("page=%+v err=%v", first, err)
	}
	second, err := svc.List(ctx, model.ListOptions{Status: model.StatusCompleted, Limit: 2, Offset: 2})
	if err != nil || len(second.Items) != 1 || second.HasMore || first.Items[1].ID == second.Items[0].ID {
		t.Fatalf("page=%+v err=%v", second, err)
	}
	failed, err := svc.List(ctx, model.ListOptions{Status: model.StatusFailed, Limit: 20})
	if err != nil || len(failed.Items) != 1 || failed.Items[0].Summary != nil || failed.Items[0].Error.Code != "test_failure" {
		t.Fatalf("failed=%+v err=%v", failed, err)
	}
	t.Log("真实约束导致第二条 issue 写入失败：状态、报告、第一条 issue 全部回滚；NULL、空数组、分页和失败筛选通过")
}

func TestHTTPThroughCompatibleModelToPostgreSQL(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	db.SetMaxOpenConns(1) // 只有一根连接；如果 Service 把连接跨模型调用占住，下面的 Ping 会超时。
	repo := repository.NewPostgres(db, 3*time.Second)
	var calls atomic.Int32
	var reject atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := repo.Ping(ctx); err != nil {
			t.Error("LLM 调用期间连接池被占住：", err)
		}
		if reject.Load() {
			w.WriteHeader(429)
			return
		} // 切换到真实适配器的失败分支。
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"local-fake","choices":[{"finish_reason":"stop","message":{"content":"{\"summary\":\"local test\",\"issues\":[]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)
	}))
	defer upstream.Close()
	engine, err := reviewer.NewCompatible(reviewer.Options{BaseURL: upstream.URL, APIKey: "fake-only", Model: "local-fake", Timeout: 3 * time.Second, MaxOutputTokens: 100, TokenLimitField: "max_completion_tokens", ResponseFormat: "json_object"})
	if err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(handler.NewRouter(service.New(repo, engine, 3*time.Second), repo, log.New(io.Discard, "", 0), 5*time.Second))
	defer app.Close()
	client := &http.Client{Timeout: 10 * time.Second} // 客户端也限时，测试失败时不永久挂住。
	created, err := client.Post(app.URL+"/reviews", "application/json", strings.NewReader(`{"code":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(created.Body)
	created.Body.Close()
	if created.StatusCode != 201 {
		t.Fatalf("status=%d body=%s", created.StatusCode, raw)
	}
	fetched, err := client.Get(app.URL + created.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := io.ReadAll(fetched.Body)
	fetched.Body.Close()
	if fetched.StatusCode != 200 || string(raw) != string(saved) || calls.Load() != 1 {
		t.Fatalf("roundtrip changed or GET called AI")
	}
	reject.Store(true)
	failed, err := client.Post(app.URL+"/reviews", "application/json", strings.NewReader(`{"code":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, failed.Body)
	failed.Body.Close()
	if failed.StatusCode != 503 || failed.Header.Get("Location") == "" {
		t.Fatalf("failure status=%d", failed.StatusCode)
	}
	failedTask, err := client.Get(app.URL + failed.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	defer failedTask.Body.Close()
	var task model.Review
	if err := json.NewDecoder(failedTask.Body).Decode(&task); err != nil {
		t.Fatal(err)
	}
	if task.Status != model.StatusFailed || task.Error.Code != "upstream_busy" || task.Result != nil || calls.Load() != 2 {
		t.Fatalf("failed task=%+v calls=%d", task, calls.Load())
	}
	t.Log("客户端 HTTP → 真实兼容适配器 → 本机假 LLM HTTP → PostgreSQL → GET 完整链路通过；无外部 API 消耗")
}

func TestMigrationRejectsChangedHistory(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET checksum='tampered'`); err != nil {
		t.Fatal(err)
	} // 只改随机测试 schema。
	if err := migrations.Check(ctx, db); err == nil {
		t.Fatal("changed checksum accepted at startup")
	}
	if err := migrations.Up(ctx, db); err == nil {
		t.Fatal("changed checksum silently ignored by up")
	}
}
