package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/idempotency"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/worker"
	"github.com/redis/go-redis/v9"
)

func redisFixture(t *testing.T) (*redis.Client, string) {
	t.Helper()
	raw := os.Getenv("TEST_REDIS_URL")
	if raw == "" {
		t.Skip("未设置 TEST_REDIS_URL，跳过真实 Redis 验证")
	}
	options, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal("invalid TEST_REDIS_URL")
	}
	options.MaxRetries = -1
	options.DialTimeout = time.Second
	options.ReadTimeout = time.Second
	options.WriteTimeout = time.Second
	options.ContextTimeoutEnabled = true
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatal("test Redis unreachable")
	}
	prefix := fmt.Sprintf("ai-code-reviewer.review.test.%d", time.Now().UnixNano())
	// 只清理本测试独占前缀，绝不 FLUSHDB/FLUSHALL。
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		iter := client.Scan(ctx, 0, prefix+":*", 100).Iterator()
		for iter.Next(ctx) {
			if err := client.Del(ctx, iter.Val()).Err(); err != nil {
				t.Error(err)
			}
		}
		if err := iter.Err(); err != nil {
			t.Error(err)
		}
	})
	return client, prefix
}

func TestRedisAtomicAcquireExpiryAndOwnerSafeRelease(t *testing.T) {
	client, prefix := redisFixture(t)
	gate := idempotency.NewRedisGate(client, prefix, 500*time.Millisecond, time.Second)
	if ok, err := gate.Acquire(t.Context(), "delivery", "old"); !ok || err != nil {
		t.Fatalf("acquire %v %v", ok, err)
	}
	if ok, err := gate.Acquire(t.Context(), "delivery", "new"); ok || err != nil {
		t.Fatalf("duplicate %v %v", ok, err)
	}
	if err := gate.Release(t.Context(), "delivery", "stranger"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := gate.Acquire(t.Context(), "delivery", "new"); ok {
		t.Fatal("wrong owner deleted lock")
	}
	// 真实 TTL 到期后新 owner 抢到锁，旧请求随后执行 defer 也不能删掉它。
	time.Sleep(600 * time.Millisecond)
	if ok, err := gate.Acquire(t.Context(), "delivery", "new"); !ok || err != nil {
		t.Fatalf("expiry %v %v", ok, err)
	}
	if err := gate.Release(t.Context(), "delivery", "old"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := gate.Acquire(t.Context(), "delivery", "third"); ok {
		t.Fatal("old owner deleted new lock")
	}
	if err := gate.Release(t.Context(), "delivery", "new"); err != nil {
		t.Fatal(err)
	}
	if ok, err := gate.Acquire(t.Context(), "delivery", "third"); !ok || err != nil {
		t.Fatalf("release %v %v", ok, err)
	}
}

func sourceInput(delivery string) model.ReviewInput {
	return model.ReviewInput{Source: &model.GitHubSource{DeliveryID: delivery, Event: "push", Repo: "acme/demo", Ref: "refs/heads/main", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA}}
}

// unavailableGate 精确模拟 Redis 网络故障；仍使用真实 PostgreSQL 验证降级并发。
type unavailableGate struct{}

func (unavailableGate) Acquire(context.Context, string, string) (bool, error) {
	return false, context.DeadlineExceeded
}
func (unavailableGate) Release(context.Context, string, string) error { return nil }

func TestDeliveryConcurrentSubmissionAndRedisFallback(t *testing.T) {
	for _, realRedis := range []bool{true, false} {
		t.Run(fmt.Sprintf("redis=%t", realRedis), func(t *testing.T) {
			db, _ := isolatedDB(t)
			mustMigrate(t, db)
			repo := repository.NewPostgres(db, 5*time.Second)
			var gate service.DeliveryGate = unavailableGate{}
			if realRedis {
				client, prefix := redisFixture(t)
				gate = idempotency.NewRedisGate(client, prefix, 15*time.Second, time.Second)
			}
			// 两个业务对象共享数据库/Redis，互斥不依赖单个 Go 对象的内存。
			services := []*service.Idempotent{service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0)), service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0))}
			const n = 24
			ids := make(chan string, n)
			failures := make(chan error, n)
			var wg sync.WaitGroup
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					for {
						r, err := services[i%2].Create(ctx, sourceInput("same-delivery"))
						if errors.Is(err, model.ErrDeliveryInProgress) && ctx.Err() == nil {
							time.Sleep(10 * time.Millisecond)
							continue
						}
						if err != nil {
							failures <- err
							return
						}
						ids <- r.ID
						return
					}
				}(i)
			}
			wg.Wait()
			close(ids)
			close(failures)
			for err := range failures {
				t.Error(err)
			}
			unique := map[string]bool{}
			count := 0
			for id := range ids {
				unique[id] = true
				count++
			}
			if len(unique) != 1 || count != n {
				t.Fatalf("responses=%d unique=%v", count, unique)
			}
			for _, table := range []string{"github_deliveries", "review_tasks", "review_outbox"} {
				var n int
				if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 1 {
					t.Fatalf("%s count=%d err=%v", table, n, err)
				}
			}
			changed := sourceInput("same-delivery")
			changed.Source.HeadSHA = strings.Repeat("c", 40)
			if _, err := services[0].Create(t.Context(), changed); !errors.Is(err, model.ErrDeliveryConflict) {
				t.Fatalf("conflict %v", err)
			}
			// 新服务/Redis 全部失效仍可找回原任务；不同 delivery 同 SHA 则是新事件。
			restarted := service.NewIdempotent(repo, unavailableGate{}, log.New(io.Discard, "", 0))
			replayed, err := restarted.Create(t.Context(), sourceInput("same-delivery"))
			if err != nil || !replayed.Replayed || !unique[replayed.ID] {
				t.Fatalf("replay %+v %v", replayed, err)
			}
			fresh, err := restarted.Create(t.Context(), sourceInput("different-delivery"))
			if err != nil || unique[fresh.ID] {
				t.Fatalf("new delivery %+v %v", fresh, err)
			}
		})
	}
}

func TestDeliveryTransactionRollsBackAllThreeTables(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	repo := repository.NewPostgres(db, time.Second)
	// 模拟 Outbox 写入故障：前两张表的写入必须一并回滚。
	if _, err := db.Exec(`ALTER TABLE review_outbox ADD CONSTRAINT injected_failure CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	svc := service.NewIdempotent(repo, unavailableGate{}, log.New(io.Discard, "", 0))
	if _, err := svc.Create(t.Context(), sourceInput("retryable")); !errors.Is(err, model.ErrPersistence) {
		t.Fatalf("failure %v", err)
	}
	for _, table := range []string{"github_deliveries", "review_tasks", "review_outbox"} {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s=%d %v", table, n, err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE review_outbox DROP CONSTRAINT injected_failure`); err != nil {
		t.Fatal(err)
	}
	if r, err := svc.Create(t.Context(), sourceInput("retryable")); err != nil || r.Replayed {
		t.Fatalf("retry %+v %v", r, err)
	}
}

func TestIdempotentWebhookHTTPContract(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	client, prefix := redisFixture(t)
	gate := idempotency.NewRedisGate(client, prefix, 15*time.Second, time.Second)
	svc := service.NewIdempotent(repository.NewPostgres(db, time.Second), gate, log.New(io.Discard, "", 0))
	const secret = "test-secret"
	router := handler.NewWebhookRouter(svc, log.New(io.Discard, "", 0), secret, []string{"acme/demo"}, 5*time.Second)
	raw, err := os.ReadFile("../examples/push.json")
	if err != nil {
		t.Fatal(err)
	}
	send := func(body []byte, delivery string, valid bool) *httptest.ResponseRecorder {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req := httptest.NewRequest("POST", "/webhook/github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", delivery)
		if valid {
			req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	if w := send(raw, "invalid-signature", false); w.Code != 401 {
		t.Fatalf("signature %d", w.Code)
	}
	if keys, err := client.Keys(t.Context(), prefix+":*").Result(); err != nil || len(keys) != 0 {
		t.Fatalf("unauthenticated request touched Redis: %v %v", keys, err)
	}
	if ok, err := gate.Acquire(t.Context(), "busy", "other-owner"); !ok || err != nil {
		t.Fatal(err)
	}
	if w := send(raw, "busy", true); w.Code != 409 || w.Header().Get("Retry-After") != "1" || !strings.Contains(w.Body.String(), "delivery_in_progress") {
		t.Fatalf("busy %d %s", w.Code, w.Body.String())
	}
	first := send(raw, "http-delivery", true)
	if first.Code != 202 {
		t.Fatalf("first %d %s", first.Code, first.Body.String())
	}
	second := send(append(append([]byte{}, raw...), '\n'), "http-delivery", true)
	if second.Code != 200 || second.Header().Get("Idempotency-Replayed") != "true" || first.Header().Get("Location") != second.Header().Get("Location") {
		t.Fatalf("duplicate %d %s", second.Code, second.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	payload["after"] = strings.Repeat("c", 40)
	changed, _ := json.Marshal(payload)
	if w := send(changed, "http-delivery", true); w.Code != 409 || !strings.Contains(w.Body.String(), "delivery_conflict") {
		t.Fatalf("conflict %d %s", w.Code, w.Body.String())
	}
}

// lostCommitReply 在真正 Commit 之后伪造一次响应丢失；不能用纯内存替身证明数据库窗口。
type lostCommitReply struct {
	*repository.PostgresRepository
	lost bool
}

func (r *lostCommitReply) SubmitDelivery(ctx context.Context, task model.Review, fingerprint string) (model.Review, error) {
	result, err := r.PostgresRepository.SubmitDelivery(ctx, task, fingerprint)
	if err == nil && !r.lost {
		r.lost = true
		return model.Review{}, model.ErrPersistence
	}
	return result, err
}

func TestDeliveryAfterCommitResponseLossAndFailedReplay(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	repo := &lostCommitReply{PostgresRepository: repository.NewPostgres(db, time.Second)}
	svc := service.NewIdempotent(repo, unavailableGate{}, log.New(io.Discard, "", 0))
	if _, err := svc.Create(t.Context(), sourceInput("lost-response")); !errors.Is(err, model.ErrPersistence) {
		t.Fatalf("expected unknown commit result: %v", err)
	}
	got, err := svc.Create(t.Context(), sourceInput("lost-response"))
	if err != nil || !got.Replayed {
		t.Fatalf("retry %+v %v", got, err)
	}
	if err := repo.Start(t.Context(), got.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.Fail(t.Context(), got.ID, model.Failure{Code: "test_failure", Message: "test"}); err != nil {
		t.Fatal(err)
	}
	failed, err := svc.Create(t.Context(), sourceInput("lost-response"))
	if err != nil || failed.ID != got.ID || failed.Status != model.StatusFailed || !failed.Replayed {
		t.Fatalf("failed replay %+v %v", failed, err)
	}
	var tasks int
	if err := db.QueryRow("SELECT count(*) FROM review_tasks").Scan(&tasks); err != nil || tasks != 1 {
		t.Fatalf("tasks=%d %v", tasks, err)
	}
}

func TestIdempotentDeliveryThroughRabbitMQWorker(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	redisClient, redisPrefix := redisFixture(t)
	raw, prefix, _ := brokerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 3*time.Second)
	logger := log.New(io.Discard, "", 0)
	svc := service.NewIdempotent(repo, idempotency.NewRedisGate(redisClient, redisPrefix, 15*time.Second, time.Second), logger)
	first, err := svc.Create(ctx, sourceInput("e2e-delivery"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Create(ctx, sourceInput("e2e-delivery"))
	if err != nil || first.ID != second.ID || !second.Replayed {
		t.Fatalf("duplicate %+v %v", second, err)
	}
	publisher, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	if sent, err := repo.DispatchOne(ctx, publisher.Publish); err != nil || !sent {
		t.Fatalf("publish %t %v", sent, err)
	}
	if sent, err := repo.DispatchOne(ctx, publisher.Publish); err != nil || sent {
		t.Fatalf("duplicate outbox %t %v", sent, err)
	}
	consumer, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	deliveries, err := consumer.Consume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ghServer := httptest.NewServer(fixture.GitHubHandler())
	defer ghServer.Close()
	changes, err := github.NewClient(ghServer.URL, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	engine := &countingReviewer{next: reviewer.NewDemo()}
	w := worker.Worker{Repo: repo, Reviewer: engine, Changes: changes, TaskTimeout: 5 * time.Second, Lease: 30 * time.Second, FinalizeTimeout: 3 * time.Second, Logger: logger}
	if err := w.Handle(ctx, nextDelivery(t, ctx, deliveries)); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetByID(ctx, first.ID)
	if err != nil || saved.Status != model.StatusCompleted || saved.Attempts != 1 || engine.calls.Load() != 1 {
		t.Fatalf("result=%+v calls=%d %v", saved, engine.calls.Load(), err)
	}
	last, err := svc.Create(ctx, sourceInput("e2e-delivery"))
	if err != nil || last.ID != first.ID || !last.Replayed || last.Status != model.StatusCompleted {
		t.Fatalf("completed replay %+v %v", last, err)
	}
}
