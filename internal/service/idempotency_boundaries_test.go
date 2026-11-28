package service_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

// 函数字段让每个测试能在准确的位置注入故障，而不必等待真实网络超时。
// 嵌入原有测试仓库，复用与本测试无关的查询方法；这不是生产数据库实现。
type boundaryRepository struct {
	*testutil.Repository
	submit func(context.Context, model.Review, string) (model.Review, error)
	find   func(context.Context, string, string) (model.Review, error)
}

func (r *boundaryRepository) SubmitDelivery(ctx context.Context, task model.Review, fingerprint string) (model.Review, error) {
	return r.submit(ctx, task, fingerprint)
}

func (r *boundaryRepository) FindDelivery(ctx context.Context, delivery, fingerprint string) (model.Review, error) {
	return r.find(ctx, delivery, fingerprint)
}

type boundaryGate struct {
	acquire func(context.Context, string, string) (bool, error)
	release func(context.Context, string, string) error
}

func (g boundaryGate) Acquire(ctx context.Context, delivery, owner string) (bool, error) {
	return g.acquire(ctx, delivery, owner)
}

func (g boundaryGate) Release(ctx context.Context, delivery, owner string) error {
	return g.release(ctx, delivery, owner)
}

// 编译期断言：方法签名不满足接口时，这个文件就无法编译。
var _ service.DeliveryRepository = (*boundaryRepository)(nil)
var _ service.DeliveryGate = boundaryGate{}

func TestIdempotencyCleanupSurvivesRequestCancellation(t *testing.T) {
	// 客户端断开可能发生在提交之前，也可能恰好发生在提交成功之后。
	for _, committed := range []bool{false, true} {
		name := "before_commit"
		if committed {
			name = "after_commit"
		}
		t.Run(name, func(t *testing.T) {
			type requestKey struct{}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), requestKey{}, "trace-123"))
			defer cancel()
			var lockedDelivery, lockedOwner string
			releases := 0
			gate := boundaryGate{
				acquire: func(ctx context.Context, delivery, owner string) (bool, error) {
					if ctx.Err() != nil {
						t.Fatal("request was canceled before acquisition")
					}
					lockedDelivery, lockedOwner = delivery, owner
					return true, nil
				},
				release: func(cleanup context.Context, delivery, owner string) error {
					releases++
					if cleanup.Err() != nil || cleanup.Value(requestKey{}) != "trace-123" {
						t.Fatal("cleanup must survive cancellation and retain request values")
					}
					deadline, ok := cleanup.Deadline()
					if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > time.Second {
						t.Fatal("cleanup must have its own bounded deadline")
					}
					if delivery != lockedDelivery || owner != lockedOwner || owner == "" {
						t.Fatal("cleanup must release only this request's owner")
					}
					return nil
				},
			}
			repo := &boundaryRepository{Repository: testutil.NewRepository()}
			repo.submit = func(_ context.Context, task model.Review, _ string) (model.Review, error) {
				cancel() // 精确模拟客户端断开，不需要 Sleep 或真实 socket。
				if committed {
					return task, nil
				}
				return model.Review{}, context.Canceled
			}
			svc := service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0))
			got, err := svc.Create(ctx, deliveryInput())
			if releases != 1 {
				t.Fatalf("release calls=%d, want 1", releases)
			}
			if committed {
				if err != nil || got.ID != lockedOwner {
					t.Fatalf("committed result was lost: %+v %v", got, err)
				}
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("want cancellation, got %v", err)
			}
		})
	}
}

func TestIdempotencyReleaseFailureKeepsCommittedReceipt(t *testing.T) {
	var logs bytes.Buffer
	var committedID string
	releases := 0
	repo := &boundaryRepository{Repository: testutil.NewRepository()}
	repo.submit = func(_ context.Context, task model.Review, _ string) (model.Review, error) {
		committedID = task.ID
		return task, nil
	}
	gate := boundaryGate{
		acquire: func(context.Context, string, string) (bool, error) { return true, nil },
		release: func(context.Context, string, string) error {
			releases++
			return errors.New("redis://secret-password@example.invalid:6379: timeout")
		},
	}
	svc := service.NewIdempotent(repo, gate, log.New(&logs, "", 0))
	got, err := svc.Create(t.Context(), deliveryInput())
	if err != nil || committedID == "" || got.ID != committedID || releases != 1 {
		t.Fatalf("cleanup failure replaced successful receipt: %+v %v", got, err)
	}
	if !strings.Contains(logs.String(), "release unconfirmed") || strings.Contains(logs.String(), "secret-password") {
		t.Fatalf("expected a safe cleanup warning, got %q", logs.String())
	}
}

func TestIdempotencyUnknownAcquisitionFallsBackWithoutUnlocking(t *testing.T) {
	var logs bytes.Buffer
	submits := 0
	repo := &boundaryRepository{Repository: testutil.NewRepository()}
	repo.submit = func(_ context.Context, _ model.Review, _ string) (model.Review, error) {
		submits++
		// 数据库告诉我们该投递已经存在。Redis 超时本身不能提供这个结论。
		return model.Review{ID: "durable-original", Status: model.StatusPending, Replayed: true}, nil
	}
	gate := boundaryGate{
		acquire: func(context.Context, string, string) (bool, error) {
			// SET 可能已经成功，但回复丢失；客户端只能报告未知结果。
			return false, errors.New("redis://secret-password@example.invalid:6379: reply lost")
		},
		release: func(context.Context, string, string) error {
			t.Fatal("unknown ownership must not enter the successful-acquisition cleanup path")
			return nil
		},
	}
	got, err := service.NewIdempotent(repo, gate, log.New(&logs, "", 0)).Create(t.Context(), deliveryInput())
	if err != nil || submits != 1 || got.ID != "durable-original" || !got.Replayed {
		t.Fatalf("fallback result=%+v submits=%d err=%v", got, submits, err)
	}
	if !strings.Contains(logs.String(), "falling back") || strings.Contains(logs.String(), "secret-password") {
		t.Fatalf("expected a safe fallback warning, got %q", logs.String())
	}
}

func TestIdempotencyBusyLookupFailureIsNotAcknowledged(t *testing.T) {
	repo := &boundaryRepository{Repository: testutil.NewRepository()}
	repo.find = func(context.Context, string, string) (model.Review, error) {
		return model.Review{}, model.ErrPersistence
	}
	repo.submit = func(context.Context, model.Review, string) (model.Review, error) {
		t.Fatal("busy path must not submit a second task")
		return model.Review{}, nil
	}
	gate := boundaryGate{
		acquire: func(context.Context, string, string) (bool, error) { return false, nil },
		release: func(context.Context, string, string) error {
			t.Fatal("this request never acquired the lock")
			return nil
		},
	}
	got, err := service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0)).Create(t.Context(), deliveryInput())
	if !errors.Is(err, model.ErrPersistence) || got.ID != "" || got.Replayed {
		t.Fatalf("lookup failure must not become a successful duplicate: %+v %v", got, err)
	}
}

func TestIdempotencyFingerprintTracksReviewScope(t *testing.T) {
	// 不复制生产 SHA256 算法；只检查相同业务输入稳定、不同审查范围可区分。
	input := deliveryInput()
	input.Source.Event, input.Source.Action = "pull_request", "opened"
	input.Source.PRNumber, input.Source.Ref = 7, "feature"
	var fingerprints, candidates []string
	repo := &boundaryRepository{Repository: testutil.NewRepository()}
	repo.submit = func(_ context.Context, task model.Review, fingerprint string) (model.Review, error) {
		fingerprints = append(fingerprints, fingerprint)
		candidates = append(candidates, task.ID)
		return task, nil
	}
	gate := boundaryGate{
		acquire: func(context.Context, string, string) (bool, error) { return true, nil },
		release: func(context.Context, string, string) error { return nil },
	}
	svc := service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0))
	for i := 0; i < 2; i++ {
		if _, err := svc.Create(t.Context(), input); err != nil {
			t.Fatal(err)
		}
	}
	if candidates[0] == candidates[1] || fingerprints[0] != fingerprints[1] {
		t.Fatal("random candidate IDs must not affect the business fingerprint")
	}
	for _, tc := range []struct {
		name   string
		change func(*model.GitHubSource)
	}{
		{"repo", func(s *model.GitHubSource) { s.Repo = "acme/another" }},
		{"base", func(s *model.GitHubSource) { s.BaseSHA = strings.Repeat("c", 40) }},
		{"head", func(s *model.GitHubSource) { s.HeadSHA = strings.Repeat("d", 40) }},
		{"ref", func(s *model.GitHubSource) { s.Ref = "another-branch" }},
		{"pr_number", func(s *model.GitHubSource) { s.PRNumber++ }},
		{"action", func(s *model.GitHubSource) { s.Action = "synchronize" }},
		{"event", func(s *model.GitHubSource) {
			s.Event, s.Action, s.PRNumber, s.Ref = "push", "", 0, "refs/heads/main"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copySource := *input.Source // 值拷贝：避免这个子测试污染后续子测试。
			tc.change(&copySource)
			if _, err := svc.Create(t.Context(), model.ReviewInput{Source: &copySource}); err != nil {
				t.Fatal(err)
			}
			if fingerprints[len(fingerprints)-1] == fingerprints[0] {
				t.Fatal("changed review scope was not reflected in fingerprint")
			}
		})
	}
}

func TestIdempotencyLearningTrace(t *testing.T) {
	// 可执行的阅读练习：真实 Service + 单线程内存替身，不需要 Docker 或网络。
	// 这里只验证调用流程；真实唯一约束、事务和 Redis 原子性由 integration 验证。
	var saved model.Review
	var savedFingerprint string
	repo := &boundaryRepository{Repository: testutil.NewRepository()}
	repo.submit = func(_ context.Context, candidate model.Review, fingerprint string) (model.Review, error) {
		if saved.ID == "" {
			saved, savedFingerprint = candidate, fingerprint
			t.Log("Repository：首次接收，记住 task_id；真实版本在一个事务内写 delivery、task、outbox")
			return saved, nil
		}
		if savedFingerprint != fingerprint {
			t.Log("Repository：相同 delivery 对应不同审查内容，返回冲突")
			return model.Review{}, model.ErrDeliveryConflict
		}
		receipt := saved
		receipt.Replayed = true
		t.Log("Repository：重复投递，返回原 task_id；没有新建任务")
		return receipt, nil
	}
	gate := boundaryGate{
		acquire: func(context.Context, string, string) (bool, error) {
			t.Log("Gate：模拟本次取得短锁；拿锁成功不等于投递从未处理过")
			return true, nil
		},
		release: func(context.Context, string, string) error {
			t.Log("Gate：defer 清理短锁；数据库投递记录仍然保留")
			return nil
		},
	}
	svc := service.NewIdempotent(repo, gate, log.New(io.Discard, "", 0))
	first, err := svc.Create(t.Context(), deliveryInput())
	if err != nil || first.Replayed || first.ID == "" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := svc.Create(t.Context(), deliveryInput())
	if err != nil || !second.Replayed || second.ID != first.ID {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	changed := deliveryInput()
	changed.Source.HeadSHA = strings.Repeat("c", 40)
	if _, err := svc.Create(t.Context(), changed); !errors.Is(err, model.ErrDeliveryConflict) {
		t.Fatalf("changed input should conflict: %v", err)
	}
}
