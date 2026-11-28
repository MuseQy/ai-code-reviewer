package integration_test

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/service"
	"context" // 真实 MQ 操作也必须有截止时间。
	"testing"
	"time"
)

// 验证 mandatory 的实际退回语义，防止“broker 确认但没有路由”被标记成功。
func TestUnroutablePublicationKeepsOutbox(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, inspect := brokerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 5*time.Second)
	if _, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Code: "x"}); err != nil {
		t.Fatal(err)
	}
	client, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	names := queue.Topology(prefix)
	if err := inspect.QueueUnbind(names.Work, "review", names.Exchange, nil); err != nil {
		client.Close()
		t.Fatal(err)
	}
	_, err = repo.DispatchOne(ctx, client.Publish)
	client.Close() // 任何发布错误后弃用 channel，不能复用可能含迟到通知的会话。
	if err == nil {
		t.Fatal("unroutable message marked published")
	}
	var pending int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_outbox WHERE published_at IS NULL`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending=%d err=%v", pending, err)
	}
	client, err = queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close() // 重建连接会恢复绑定。
	if sent, err := repo.DispatchOne(ctx, client.Publish); err != nil || !sent {
		t.Fatalf("recovery=%v err=%v", sent, err)
	}
}

// 验证业务失败通知真的通过 Outbox 到达 DLQ，而不只是数据库出现 kind=dead。
func TestTerminalFailurePublishedToDLQ(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, inspect := brokerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 5*time.Second)
	task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		leased, err := repo.Claim(ctx, task.ID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := leased.Fail(ctx, task.ID, model.Failure{Code: "upstream_error", Message: "test failure"}); err != nil {
			t.Fatal(err)
		}
		// 只修改独立测试 schema，跳过真实 5s/10s 等待；不改变生产策略。
		if _, err := db.ExecContext(ctx, `UPDATE review_tasks SET next_attempt_at=clock_timestamp() WHERE id=$1`, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	client, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for {
		sent, err := repo.DispatchOne(ctx, client.Publish)
		if err != nil {
			t.Fatal(err)
		}
		if !sent {
			break
		}
	}
	delivery, ok, err := inspect.Get(queue.Topology(prefix).Dead, true)
	if err != nil || !ok {
		t.Fatalf("missing terminal DLQ message: %v", err)
	}
	message, err := model.ParseTaskMessage(delivery.Body)
	if err != nil || message.TaskID != task.ID {
		t.Fatalf("wrong dead message: %s", delivery.Body)
	}
}
