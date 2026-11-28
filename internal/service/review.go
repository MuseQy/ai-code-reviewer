// Package service 负责业务用例，只依赖接口，不包含 SQL 或 HTTP 协议。
package service

import (
	"context"      // 传递取消，并为收尾落库创建有限的独立时间预算。
	"crypto/rand"  // 生成不依赖进程计数器的随机 ID。
	"encoding/hex" // 随机字节转换成便于放入 URL 的十六进制字符。
	"errors"       // 按类别识别审查错误。
	"fmt"          // 包装错误并保留错误链。
	"strings"      // 校验空白、文本长度和零字符。
	"time"         // 终态落库的超时类型。
	"unicode/utf8" // PostgreSQL UTF-8 文本不接受无效编码。

	"ai-code-reviewer/internal/model"
)

const MaxCodeBytes = 64 * 1024 // 64 KiB 是字节限制，不是字符数或 Token 数。

// Repository 由使用方定义；事务细节由 PostgreSQL 实现封装。
type Repository interface {
	SaveChanges(context.Context, string, model.ChangeSet) error        // running 时保存获取的 Diff，模型调用前完成。
	CreateTask(context.Context, model.Review) error                    // 生产仓库在同一事务插入 pending 与 Outbox。
	Start(context.Context, string) error                               // Worker 已 Claim 时校验当前租约；旧核心测试走同步领取。
	Complete(context.Context, string, model.ReviewResult) error        // 一次事务保存 completed、报告和全部问题。
	Fail(context.Context, string, model.Failure) error                 // 带执行凭据时安排重试或最终失败，并同事务写 Outbox。
	GetByID(context.Context, string) (model.Review, error)             // 同一数据库快照中的完整记录。
	List(context.Context, model.ListOptions) (model.ReviewPage, error) // 分页读取轻量列表。
	Ping(context.Context) error                                        // 就绪检查只探测数据库，不调用模型。
}

// Reviewer 抽象审查器接口，便于无缝切换离线演示、兼容协议或分块路由装饰器。
type Reviewer interface {
	Review(context.Context, model.ReviewInput) (model.ReviewResult, error)
}

// ChangeSource 隔离来源 API；将来 Worker 仍可按已保存的 Source 调用。
type ChangeSource interface {
	Fetch(context.Context, model.GitHubSource) (model.ChangeSet, error)
}

type Service struct {
	changes         ChangeSource  // 可选来源读取器；手动代码路径不需要它。
	repo            Repository    // 生产运行注入 PostgreSQL，单元测试可用替身。
	reviewer        Reviewer      // 不关心外层 choices/message 协议。
	finalizeTimeout time.Duration // 即使客户端断开，收尾也不能无限等待。
}

func New(repo Repository, reviewer Reviewer, finalizeTimeout time.Duration) *Service {
	return &Service{repo: repo, reviewer: reviewer, finalizeTimeout: finalizeTimeout} // main 负责组装。
}

// NewWithChanges 在原有构造器基础上增加来源读取能力，旧调用与测试可以继续使用 New。
func NewWithChanges(repo Repository, reviewer Reviewer, timeout time.Duration, source ChangeSource) *Service {
	s := New(repo, reviewer, timeout)
	s.changes = source
	return s
}

// Create 保留旧核心同步组合供回归测试；生产 HTTP 注入 Async，Worker 只调用 Process。
func (s *Service) Create(ctx context.Context, input model.ReviewInput) (model.Review, error) {
	task, err := s.Submit(ctx, input) // 确认输入已保存，才进入可能产生费用的调用。
	if err != nil {
		return model.Review{}, err
	}
	review, err := s.Process(ctx, task.ID) // 同步回归测试直接组合；真实 Worker 按消息 ID 调用 Process。
	if err != nil {
		return model.Review{}, &model.TaskError{TaskID: task.ID, Err: err}
	}
	return review, nil
}

// Submit 校验并持久提交；生产仓库保证 task+Outbox 原子性，relay 随后自动发布。
func (s *Service) Submit(ctx context.Context, input model.ReviewInput) (model.Review, error) {
	task, err := prepareTask(ctx, input)
	if err != nil {
		return model.Review{}, err
	}
	if err := s.repo.CreateTask(ctx, task); err != nil {
		return model.Review{}, err
	}
	return task, nil
}

// prepareTask 只做校验、规范化和生成 ID，不写数据库，也不访问 Redis。
// 普通提交和幂等提交共用它，避免两条入口的校验逐渐不一致。
func prepareTask(ctx context.Context, input model.ReviewInput) (model.Review, error) {
	if err := ctx.Err(); err != nil {
		return model.Review{}, err
	} // 已取消就不新建。
	input.Language = strings.ToLower(strings.TrimSpace(input.Language)) // " Go " → "go"。
	if input.Language == "" {
		input.Language = "go"
	} // 沿用默认语言。
	input.Repo = strings.TrimSpace(input.Repo) // 标签可清理空白，code 必须原样保留。
	input.CommitID = strings.TrimSpace(input.CommitID)
	input.File = strings.TrimSpace(input.File)
	for _, field := range []struct {
		name, value string
		max         int
		required    bool
	}{
		{"code", input.Code, MaxCodeBytes, input.Source == nil},
		{"language", input.Language, 32, true},
		{"repo", input.Repo, 256, false},
		{"commit_id", input.CommitID, 128, false},
		{"file", input.File, 512, false},
	} { // 表驱动校验：字段名、实际值、字节上限、是否必填。
		if field.required && strings.TrimSpace(field.value) == "" {
			return model.Review{}, fmt.Errorf("%w: %s 不能为空或只有空白", model.ErrInvalidInput, field.name)
		}
		if len(field.value) > field.max || !utf8.ValidString(field.value) || strings.ContainsRune(field.value, '\x00') {
			return model.Review{}, fmt.Errorf("%w: %s 必须为无零字符的 UTF-8 文本且不超过 %d 字节", model.ErrInvalidInput, field.name, field.max)
		} // PostgreSQL text 不支持 U+0000；必须在调用模型之前拒绝。
	}
	if input.Changes != nil {
		return model.Review{}, fmt.Errorf("%w: Diff 只能由服务端获取", model.ErrInvalidInput)
	}
	if input.Source != nil {
		if err := input.Source.Validate(); err != nil {
			return model.Review{}, err
		}
		if input.Code != "" {
			return model.Review{}, fmt.Errorf("%w: Source 与手动 code 不能混用", model.ErrInvalidInput)
		}
		input.Repo, input.CommitID, input.Language, input.File = input.Source.Repo, input.Source.HeadSHA, "diff", ""
	}
	idBytes := make([]byte, 16) // 16 字节提供 128 位随机空间。
	if _, err := rand.Read(idBytes); err != nil {
		return model.Review{}, fmt.Errorf("generate ID: %w", err)
	}
	task := model.Review{
		ID: "review-" + hex.EncodeToString(idBytes), Language: input.Language, Code: input.Code,
		Repo: input.Repo, CommitID: input.CommitID, File: input.File, Status: model.StatusPending, Source: input.Source,
	} // 时间由数据库生成；这里仅返回提交凭据，完整查询视图由 GetByID 返回。
	return task, nil
}

// Process 从数据库恢复输入，然后原子领取；不会持有事务或连接等待 LLM。
func (s *Service) Process(ctx context.Context, id string) (model.Review, error) {
	task, err := s.repo.GetByID(ctx, id) // 队列只携带 ID，从数据库恢复原输入。
	if err != nil {
		return model.Review{}, err
	}
	if err := s.repo.Start(ctx, id); err != nil {
		return model.Review{}, err
	} // 竞争失败者不能调用模型。
	result, reviewErr := s.execute(ctx, task) // GitHub 获取、保存快照和模型调用都在短事务之外编排。
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.finalizeTimeout)
	defer cancel() // 只为有限落库去掉请求取消；不能用这个上下文再开始模型调用。
	if reviewErr != nil {
		if err := s.repo.Fail(finishCtx, id, failureFor(reviewErr)); err != nil {
			return model.Review{}, fmt.Errorf("%w: failed 状态未确认保存", model.ErrPersistence)
		} // DB 也失败时，不能承诺重试或最终失败已持久化。
		return model.Review{}, reviewErr // 保留错误分类；异步 Worker 依据持久状态决定确认，旧同步入口据此映射 HTTP。
	}
	if result.Issues == nil {
		result.Issues = []model.Issue{}
	} // 无问题统一为 []。
	if err := s.repo.Complete(finishCtx, id, result); err != nil {
		return model.Review{}, err // 提交结果未知时不能强行再写 failed，应按 ID 查询。
	}
	return s.repo.GetByID(finishCtx, id) // 返回数据库中的时间精度，避免 POST 与 GET 不一致。
}

func (s *Service) GetByID(ctx context.Context, id string) (model.Review, error) {
	return s.repo.GetByID(ctx, id) // 查询绝不触发模型。
}

func (s *Service) List(ctx context.Context, options model.ListOptions) (model.ReviewPage, error) {
	if options.Limit == 0 {
		options.Limit = 20
	} // 缺省值属于业务规则。
	if options.Limit < 1 || options.Limit > 100 || options.Offset < 0 || options.Offset > 10000 {
		return model.ReviewPage{}, fmt.Errorf("%w: limit 必须为 1..100，offset 必须为 0..10000", model.ErrInvalidInput)
	}
	switch options.Status {
	case "", model.StatusPending, model.StatusRunning, model.StatusCompleted, model.StatusFailed:
	default:
		return model.ReviewPage{}, fmt.Errorf("%w: status 必须为 pending/running/completed/failed", model.ErrInvalidInput)
	}
	return s.repo.List(ctx, options)
}

func (s *Service) Ready(ctx context.Context) error { return s.repo.Ping(ctx) } // 与进程存活探针分离。

// failureFor 使用固定安全文案，不把提交代码、Key、供应商原始错误保存到公开记录。
func failureFor(err error) model.Failure {
	switch {
	case errors.Is(err, model.ErrTokenBudget):
		return model.Failure{Code: "token_budget", Message: "输入超过分块或累计 Token 估算预算，未调用模型"}
	case errors.Is(err, context.DeadlineExceeded):
		return model.Failure{Code: "request_timeout", Message: "审查超时"}
	case errors.Is(err, context.Canceled):
		return model.Failure{Code: "request_canceled", Message: "审查请求已取消"}
	case errors.Is(err, model.ErrGitHubBusy):
		return model.Failure{Code: "github_busy", Message: "GitHub API 限流"}
	case errors.Is(err, model.ErrGitHub):
		return model.Failure{Code: "github_error", Message: "GitHub Diff 获取失败"}
	case errors.Is(err, model.ErrDiffLimit):
		return model.Failure{Code: "diff_limit", Message: "Diff 超过范围或无法确认完整性"}
	case errors.Is(err, model.ErrUpstreamBusy):
		return model.Failure{Code: "upstream_busy", Message: "大模型服务限流"}
	case errors.Is(err, model.ErrInvalidResult):
		return model.Failure{Code: "invalid_model_output", Message: "大模型输出未通过校验"}
	case errors.Is(err, model.ErrUpstream):
		return model.Failure{Code: "upstream_error", Message: "大模型调用失败"}
	default:
		return model.Failure{Code: "review_failed", Message: "审查器内部错误"}
	}
}
