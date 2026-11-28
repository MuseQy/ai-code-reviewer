package integration_test

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"context"     // 测试的总预算。
	"errors"      // 校验错误分类。
	"sync"        // 模拟多个 Worker 争抢。
	"sync/atomic" // 并发计数不引入测试自身的数据竞争。
	"testing"     // 真实 DB 测试，沿用随机 schema 隔离。
	"time"        // 使用数据库时间模拟租约过期，避免等待 90s。
)

func TestOutboxAtomicSubmitAndPublishFailure(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 3*time.Second)
	svc := service.NewAsync(repo)
	// 故意让 Outbox INSERT 失败，证明不会遗留没有消息的任务。
	if _, err := db.ExecContext(ctx, `ALTER TABLE review_outbox ADD CONSTRAINT reject_test CHECK (false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, model.ReviewInput{Code: "x"}); err == nil {
		t.Fatal("expected rejected outbox")
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_tasks`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan task=%d err=%v", count, err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE review_outbox DROP CONSTRAINT reject_test`); err != nil {
		t.Fatal(err)
	}
	task, err := svc.Create(ctx, model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != model.StatusPending {
		t.Fatal("submission executed review")
	}
	_, err = repo.DispatchOne(ctx, func(context.Context, string, string, []byte) error { return errors.New("broker down") })
	if err == nil {
		t.Fatal("failed publish treated as success")
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_outbox WHERE published_at IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unsent=%d err=%v", count, err)
	}
	sent, err := repo.DispatchOne(ctx, func(_ context.Context, kind, id string, body []byte) error {
		message, err := model.ParseTaskMessage(body)
		if err != nil || message.TaskID != task.ID || kind != "review" || id == "" {
			t.Fatalf("bad publication: %s", body)
		}
		return nil
	})
	if err != nil || !sent {
		t.Fatalf("dispatch=%v err=%v", sent, err)
	}
}

func TestLeaseConcurrencyRecoveryAndFencing(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 3*time.Second)
	task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.Claim(ctx, task.ID, time.Minute)
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, model.ErrStateConflict) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("winners=%d", winners.Load())
	}
	// 改随机测试 schema 的时钟字段模拟崩溃，生产恢复逻辑不会无条件重置 running。
	if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	if recovered, err := repo.RecoverOne(ctx); err != nil || !recovered {
		t.Fatalf("recover=%v %v", recovered, err)
	}
	old, err := repo.Claim(ctx, task.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	} // 第二次执行。
	if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RecoverOne(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := repo.Claim(ctx, task.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	} // 第三次执行。
	if err := old.Fail(ctx, task.ID, model.Failure{Code: "upstream_error", Message: "late"}); !errors.Is(err, model.ErrStateConflict) {
		t.Fatalf("old failure wrote: %v", err)
	}
	if err := old.Complete(ctx, task.ID, model.ReviewResult{Summary: "late"}); !errors.Is(err, model.ErrStateConflict) {
		t.Fatalf("old completion wrote: %v", err)
	}
	if _, err := service.New(current, reviewer.NewDemo(), 3*time.Second).Process(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetByID(ctx, task.ID)
	if err != nil || saved.Status != model.StatusCompleted || saved.Attempts != 3 {
		t.Fatalf("task=%+v err=%v", saved, err)
	}
}

func TestBoundedRetriesAndDeadOutbox(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 3*time.Second)
	task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		leased, err := repo.Claim(ctx, task.ID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.New(leased, reviewer.NewFailureDemo(), 3*time.Second).Process(ctx, task.ID)
		if !errors.Is(err, model.ErrUpstream) {
			t.Fatalf("failure=%v", err)
		}
		saved, err := repo.GetByID(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Attempts != attempt {
			t.Fatalf("attempts=%d", saved.Attempts)
		}
		if attempt < 3 {
			if saved.Status != model.StatusPending || saved.LastErrorCode != "upstream_error" || !saved.NextAttemptAt.After(time.Now()) {
				t.Fatalf("bad retry=%+v", saved)
			}
			if _, err := repo.Claim(ctx, task.ID, time.Minute); !errors.Is(err, model.ErrStateConflict) {
				t.Fatal("retry ignored backoff")
			}
			if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET next_attempt_at=clock_timestamp() WHERE id=$1`, task.ID); err != nil {
				t.Fatal(err)
			}
		} else if saved.Status != model.StatusFailed || saved.Error.Code != "upstream_error" {
			t.Fatalf("bad terminal=%+v", saved)
		}
	}
	var dead int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_outbox WHERE task_id=$1 AND kind='dead'`, task.ID).Scan(&dead); err != nil || dead != 1 {
		t.Fatalf("dead=%d err=%v", dead, err)
	}
	if _, err := repo.Claim(ctx, task.ID, time.Minute); !errors.Is(err, model.ErrStateConflict) {
		t.Fatal("fourth attempt allowed")
	}
}
