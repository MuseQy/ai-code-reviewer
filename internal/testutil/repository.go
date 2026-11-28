// Package testutil 只供 *_test.go 组装依赖；它不是数据库持久化的替代实现或运行模式。
package testutil

import (
	"ai-code-reviewer/internal/model"
	"context"       // 测试 context 是否传递到存储边界。
	"encoding/json" // 对测试结构体做深拷贝，避免共享切片和指针。
	"sort"          // 模拟历史列表的确定排序。
	"sync"          // 并发用例需要线程安全的替身。
	"time"          // 替身生成时间戳。
)

type Repository struct {
	mu    sync.Mutex              // 一个锁保护整个替身状态，代码比生产 DB 简单。
	tasks map[string]model.Review // 只存当前测试的数据。
}

func NewRepository() *Repository                     { return &Repository{tasks: make(map[string]model.Review)} }
func (m *Repository) Ping(ctx context.Context) error { return ctx.Err() } // 不冒充真的探测过数据库。
func (m *Repository) CreateTask(ctx context.Context, task model.Review) error {
	m.mu.Lock()
	defer m.mu.Unlock() // 检查重复和插入是一个临界区。
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, exists := m.tasks[task.ID]; exists {
		return model.ErrAlreadyExists
	}
	task.Status, task.CreatedAt, task.UpdatedAt = model.StatusPending, time.Now().UTC(), time.Now().UTC()
	m.tasks[task.ID] = clone(task)
	return nil
}
func (m *Repository) GetByID(ctx context.Context, id string) (model.Review, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.Review{}, err
	}
	task, exists := m.tasks[id]
	if !exists {
		return model.Review{}, model.ErrNotFound
	}
	return clone(task), nil // 调用方修改返回值不会污染替身。
}
func (m *Repository) Start(ctx context.Context, id string) error {
	return m.change(ctx, id, model.StatusPending, func(task *model.Review) { task.Status = model.StatusRunning })
}
func (m *Repository) Complete(ctx context.Context, id string, result model.ReviewResult) error {
	return m.change(ctx, id, model.StatusRunning, func(task *model.Review) { task.Status, task.Result = model.StatusCompleted, &result })
}
func (m *Repository) Fail(ctx context.Context, id string, failure model.Failure) error {
	return m.change(ctx, id, model.StatusRunning, func(task *model.Review) { task.Status, task.Error = model.StatusFailed, &failure })
}
func (m *Repository) change(ctx context.Context, id, expected string, update func(*model.Review)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	task, exists := m.tasks[id]
	if !exists || task.Status != expected {
		return model.ErrStateConflict
	}
	update(&task) // 闭包决定更新什么字段，状态检查集中在这里。
	task.UpdatedAt = time.Now().UTC()
	m.tasks[id] = clone(task)
	return nil
}
func (m *Repository) List(ctx context.Context, options model.ListOptions) (model.ReviewPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.ReviewPage{}, err
	}
	items := []model.ReviewSummary{}
	for _, task := range m.tasks {
		if options.Status != "" && task.Status != options.Status {
			continue
		}
		task = clone(task) // 列表内指针也不能指向替身内部数据。
		item := model.ReviewSummary{ID: task.ID, Language: task.Language, Repo: task.Repo, CommitID: task.CommitID,
			File: task.File, Status: task.Status, Error: task.Error, CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt}
		if task.Result != nil {
			item.Summary = &task.Result.Summary
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	page := model.ReviewPage{Items: []model.ReviewSummary{}, Limit: options.Limit, Offset: options.Offset}
	if options.Offset >= len(items) {
		return page, nil
	}
	remaining := items[options.Offset:]
	page.HasMore = len(remaining) > options.Limit
	if page.HasMore {
		remaining = remaining[:options.Limit]
	}
	page.Items = remaining
	return page, nil
}
func clone(task model.Review) model.Review {
	data, err := json.Marshal(task) // 模型全部是 JSON 可编码类型。
	if err != nil {
		panic(err)
	} // 替身自身错误应使测试立即失败。
	var copied model.Review
	if err := json.Unmarshal(data, &copied); err != nil {
		panic(err)
	}
	return copied
}
