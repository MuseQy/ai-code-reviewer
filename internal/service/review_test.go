// 业务测试不需要启动 PostgreSQL；真实事务验证在 integration 包中。
package service_test

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
	"context" // 主动模拟客户端取消。
	"errors"  // 检查错误分类。
	"testing" // Go 标准测试框架。
	"time"    // 测试收尾使用短预算。
)

type reviewerFunc func(context.Context, model.ReviewInput) (model.ReviewResult, error)

func (f reviewerFunc) Review(ctx context.Context, in model.ReviewInput) (model.ReviewResult, error) {
	return f(ctx, in)
}

// brokenRepository 只覆盖需要制造故障的方法，其他方法委托真实测试替身。
type brokenRepository struct {
	*testutil.Repository       // 嵌入类型使其他方法自动可用。
	createErr            error // 创建任务前失败。
	finishErr            error // 最终写入失败。
}

func (r *brokenRepository) CreateTask(ctx context.Context, task model.Review) error {
	if r.createErr != nil {
		return r.createErr
	}
	return r.Repository.CreateTask(ctx, task)
}
func (r *brokenRepository) Complete(ctx context.Context, id string, report model.ReviewResult) error {
	if r.finishErr != nil {
		return r.finishErr
	}
	return r.Repository.Complete(ctx, id, report)
}
func (r *brokenRepository) Fail(ctx context.Context, id string, failure model.Failure) error {
	if r.finishErr != nil {
		return r.finishErr
	}
	return r.Repository.Fail(ctx, id, failure)
}

func TestNoModelCallBeforeValidPersistedTask(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   model.ReviewInput
		storage error
	}{
		{"empty", model.ReviewInput{Code: "  "}, nil},
		{"postgres_zero_character", model.ReviewInput{Code: "x\x00y"}, nil},
		{"invalid_utf8", model.ReviewInput{Code: string([]byte{0xff})}, nil},
		{"database_failure", model.ReviewInput{Code: "x"}, model.ErrPersistence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			engine := reviewerFunc(func(context.Context, model.ReviewInput) (model.ReviewResult, error) {
				called = true
				return model.ReviewResult{}, nil
			})
			repo := &brokenRepository{Repository: testutil.NewRepository(), createErr: tc.storage}
			_, err := service.New(repo, engine, time.Second).Create(context.Background(), tc.input)
			if err == nil || called {
				t.Fatalf("err=%v model_called=%v", err, called)
			}
		})
	}
}

func TestCancellationStillPersistsTerminalState(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(map[bool]string{false: "failure", true: "valid_result"}[success], func(t *testing.T) {
			repo := testutil.NewRepository()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			engine := reviewerFunc(func(received context.Context, in model.ReviewInput) (model.ReviewResult, error) {
				if received != ctx {
					t.Error("LLM must inherit the original request context")
				}
				cancel() // 模型返回时客户端恰好断开。
				if !success {
					return model.ReviewResult{}, context.Canceled
				}
				return model.ReviewResult{Summary: "valid report", Issues: []model.Issue{}}, nil
			})
			review, err := service.New(repo, engine, time.Second).Create(ctx, model.ReviewInput{Code: "x"})
			id := review.ID
			if !success {
				var taskErr *model.TaskError
				if !errors.As(err, &taskErr) || !errors.Is(err, context.Canceled) {
					t.Fatalf("err=%v", err)
				}
				id = taskErr.TaskID
			} else if err != nil {
				t.Fatal(err)
			}
			saved, err := repo.GetByID(context.Background(), id) // 用新请求查询数据库中的最终状态。
			if err != nil {
				t.Fatal(err)
			}
			if success && (saved.Status != model.StatusCompleted || saved.Result == nil) {
				t.Fatalf("saved=%+v", saved)
			}
			if !success && (saved.Status != model.StatusFailed || saved.Error.Code != "request_canceled" || saved.Result != nil) {
				t.Fatalf("saved=%+v", saved)
			}
		})
	}
}

func TestFailureToFinalizeDoesNotInventTerminalState(t *testing.T) {
	for _, engine := range []service.Reviewer{reviewer.NewDemo(), reviewer.NewFailureDemo()} {
		repo := &brokenRepository{Repository: testutil.NewRepository(), finishErr: model.ErrPersistence}
		_, err := service.New(repo, engine, time.Second).Create(context.Background(), model.ReviewInput{Code: "x"})
		var taskErr *model.TaskError
		if !errors.As(err, &taskErr) || !errors.Is(err, model.ErrPersistence) {
			t.Fatalf("err=%v", err)
		}
		saved, _ := repo.GetByID(context.Background(), taskErr.TaskID)
		if saved.Status != model.StatusRunning || saved.Result != nil || saved.Error != nil {
			t.Fatalf("invented state: %+v", saved)
		}
	}
}

func TestSubmitAndProcessCanBeReusedWithoutHTTP(t *testing.T) {
	repo := testutil.NewRepository()
	calls := 0
	engine := reviewerFunc(func(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
		calls++
		if input.Repo != "acme/demo" || input.Code != " x\n" || input.File != "main.go" {
			t.Fatalf("input=%+v", input)
		}
		return model.ReviewResult{Summary: "ok"}, nil
	})
	svc := service.New(repo, engine, time.Second)
	task, err := svc.Submit(context.Background(), model.ReviewInput{Code: " x\n", Repo: " acme/demo ", File: "main.go"})
	if err != nil || calls != 0 {
		t.Fatalf("submit err=%v calls=%d", err, calls)
	}
	if _, err := svc.Process(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Process(context.Background(), task.ID); !errors.Is(err, model.ErrStateConflict) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}
