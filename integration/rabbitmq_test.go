package integration_test

import (
	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/worker"
	"context"       // 给真实 MQ 操作统一截止时间。
	"encoding/json" // API 凭据和队列消息。
	"errors"        // 模拟确认后发布器崩溃。
	"fmt"           // 随机命名空间。
	amqp "github.com/rabbitmq/amqp091-go"
	"io"                // 丢弃日志/读取响应。
	"log"               // Worker 测试日志。
	"net/http"          // 真实 HTTP 客户端。
	"net/http/httptest" // 本地入口和假 GitHub。
	"os"                // 显式测试连接串。
	"strings"           // 输入 Reader。
	"sync/atomic"       // 精确观察模型调用次数。
	"testing"
	"time"
)

type countingReviewer struct {
	calls atomic.Int32
	next  service.Reviewer
}

func (c *countingReviewer) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	c.calls.Add(1)
	return c.next.Review(ctx, input)
}

// brokerFixture 只删除本测试创建的随机队列/交换机；不 purge 用户演示队列。
func brokerFixture(t *testing.T) (string, string, *amqp.Channel) {
	t.Helper()
	raw := os.Getenv("TEST_RABBITMQ_URL")
	if raw == "" {
		t.Skip("未设置 TEST_RABBITMQ_URL，跳过真实 RabbitMQ 验证")
	}
	prefix := fmt.Sprintf("ai-code-reviewer.review.test.%d", time.Now().UnixNano())
	conn, err := amqp.Dial(raw)
	if err != nil {
		t.Fatal("test RabbitMQ unavailable")
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		names := queue.Topology(prefix)
		_, _ = ch.QueueDelete(names.Work, false, false, false)
		_, _ = ch.QueueDelete(names.Dead, false, false, false)
		_ = ch.ExchangeDelete(names.Exchange, false, false)
		_ = ch.ExchangeDelete(names.DeadExchange, false, false)
		_ = ch.Close()
	})
	return raw, prefix, ch
}

func nextDelivery(t *testing.T, ctx context.Context, deliveries <-chan amqp.Delivery) amqp.Delivery {
	t.Helper()
	select {
	case d, ok := <-deliveries:
		if !ok {
			t.Fatal("delivery channel closed")
		}
		return d
	case <-ctx.Done():
		t.Fatal("delivery timeout")
		return amqp.Delivery{}
	}
}

func TestRabbitMQAsyncRoundtripAndDuplicate(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, _ := brokerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 5*time.Second)
	logger := log.New(io.Discard, "", 0)
	api := httptest.NewServer(handler.NewRouter(service.NewAsync(repo), repo, logger, 3*time.Second))
	defer api.Close()
	response, err := api.Client().Post(api.URL+"/reviews", "application/json", strings.NewReader(`{"code":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	var receipt model.TaskMessage
	if err := json.NewDecoder(response.Body).Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted || receipt.TaskID == "" {
		t.Fatalf("receipt=%+v status=%d", receipt, response.StatusCode)
	}
	if task, err := repo.GetByID(ctx, receipt.TaskID); err != nil || task.Status != model.StatusPending || task.Attempts != 0 {
		t.Fatalf("API waited for work: %+v %v", task, err)
	}
	publisher, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	// Broker 确认后故意返回错误，模拟发布器在标记 Outbox 前退出，下一次会产生重复消息。
	_, err = repo.DispatchOne(ctx, func(ctx context.Context, kind, id string, body []byte) error {
		if err := publisher.Publish(ctx, kind, id, body); err != nil {
			return err
		}
		return errors.New("simulated crash after broker confirm")
	})
	if err == nil {
		t.Fatal("expected simulated crash")
	}
	if sent, err := repo.DispatchOne(ctx, publisher.Publish); err != nil || !sent {
		t.Fatalf("resend=%v %v", sent, err)
	}
	consumer, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := consumer.Consume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = nextDelivery(t, ctx, deliveries) // 收到但不 Ack，直接断开连接，验证 broker 重新投递。
	consumer.Close()
	consumer, err = queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	deliveries, err = consumer.Consume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	engine := &countingReviewer{next: reviewer.NewDemo()}
	w := worker.Worker{Repo: repo, Reviewer: engine, TaskTimeout: 5 * time.Second, Lease: 30 * time.Second, FinalizeTimeout: 3 * time.Second, Logger: logger}
	for i := 0; i < 2; i++ {
		if err := w.Handle(ctx, nextDelivery(t, ctx, deliveries)); err != nil {
			t.Fatal(err)
		}
	}
	task, err := repo.GetByID(ctx, receipt.TaskID)
	if err != nil || task.Status != model.StatusCompleted || task.Attempts != 1 || engine.calls.Load() != 1 {
		t.Fatalf("duplicate execution: task=%+v calls=%d err=%v", task, engine.calls.Load(), err)
	}
	t.Log("真实 RabbitMQ：202 → Outbox → Confirm → 消费连接断开重投 → DB 完成 → Ack；确认后崩溃导致重复消息，模型仅执行一次")
}

func TestRabbitMQDeadLettersAndGitHubSnapshot(t *testing.T) {
	db, _ := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, inspect := brokerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	repo := repository.NewPostgres(db, 5*time.Second)
	ghServer := httptest.NewServer(fixture.GitHubHandler())
	defer ghServer.Close()
	changes, err := github.NewClient(ghServer.URL, "", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	task, err := service.NewAsync(repo).Create(ctx, model.ReviewInput{Source: &model.GitHubSource{Event: "push", DeliveryID: "mq-test", Repo: "acme/demo", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA, Ref: "refs/heads/main"}})
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	consumer, err := queue.Connect(raw, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	deliveries, err := consumer.Consume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := worker.Worker{Repo: repo, Reviewer: reviewer.NewDemo(), Changes: changes, TaskTimeout: 5 * time.Second, Lease: 30 * time.Second, FinalizeTimeout: 3 * time.Second, Logger: log.New(io.Discard, "", 0)}
	if _, err := repo.DispatchOne(ctx, publisher.Publish); err != nil {
		t.Fatal(err)
	}
	if err := w.Handle(ctx, nextDelivery(t, ctx, deliveries)); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetByID(ctx, task.ID)
	if err != nil || saved.Changes == nil || saved.Result == nil || len(saved.Result.Issues) != 1 || saved.Result.Issues[0].File != "divide.go" {
		t.Fatalf("snapshot lost: %+v err=%v", saved, err)
	}
	if err := publisher.Publish(ctx, "review", "bad-protocol", []byte(`{"version":99}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Handle(ctx, nextDelivery(t, ctx, deliveries)); err != nil {
		t.Fatal(err)
	}
	// broker 的 DLX 转发是异步操作，限定时间内观察 DLQ，读取的是本测试队列。
	for {
		delivery, ok, err := inspect.Get(queue.Topology(prefix).Dead, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if !strings.Contains(string(delivery.Body), "99") {
				t.Fatalf("unexpected dead body: %s", delivery.Body)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("DLQ not populated")
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Log("真实 RabbitMQ：固定 SHA Diff 任务完成并保存文件行号；未知协议消息经 Nack(false,false) 进入 DLQ")
}
