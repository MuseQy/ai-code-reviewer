package service

import (
	"context" // 同一取消信号贯穿获取、存储和审查。
	"fmt"     // 构造没有秘密的内部错误。

	"ai-code-reviewer/internal/model"
)

// execute 接受已原子领取的任务；这里编排耗时步骤，不持有数据库事务等待外部网络。
func (s *Service) execute(ctx context.Context, task model.Review) (model.ReviewResult, error) {
	input := model.ReviewInput{Language: task.Language, Code: task.Code, Repo: task.Repo,
		CommitID: task.CommitID, File: task.File, Source: task.Source, Changes: task.Changes}
	if task.Source != nil { // 手动 code 不经过 GitHub，原有行为继续保留。
		if s.changes == nil {
			return model.ReviewResult{}, fmt.Errorf("GitHub change source is not configured")
		}
		changes := task.Changes // 重试复用已经持久化的固定 SHA 快照，减少重复 GitHub 请求。
		if changes == nil {
			fetched, err := s.changes.Fetch(ctx, *task.Source) // 只按已保存的 SHA 获取，不能改为最新分支名。
			if err != nil {
				return model.ReviewResult{}, err
			} // Process 交给仓库保存失败类别，并安排有限重试或最终 failed。
			if err := s.repo.SaveChanges(ctx, task.ID, fetched); err != nil {
				return model.ReviewResult{}, err // 快照未确认落库，不开始可能计费的模型调用。
			}
			changes = &fetched
		}
		input.Changes = changes                                         // Reviewer 使用与数据库保存一致的内容。
		if len(changes.Files) == 0 && !supportsTaskReview(s.reviewer) { // 删除、二进制等可能让本次没有可定位的新增文本。
			return model.ReviewResult{Summary: "本次范围内没有可审查的新增文本行；请查看 changes.skipped，这不表示代码安全。",
				Issues: []model.Issue{}, Metadata: model.ReviewMetadata{Provider: "none", Model: "not-called", PromptVersion: "not-applicable"}}, nil
		}
	}
	if detailed, ok := s.reviewer.(TaskReviewer); ok {
		sink, _ := s.repo.(model.CallRecorder)
		return detailed.ReviewTask(ctx, input, task.ID, task.Attempts, sink)
	}
	return s.reviewer.Review(ctx, input) // 模型完成后，Process 才开始终态事务。
}

// TaskReviewer 是可选扩展接口；旧审查器和历史测试仍只实现 Review。
type TaskReviewer interface {
	ReviewTask(context.Context, model.ReviewInput, string, int, model.CallRecorder) (model.ReviewResult, error)
}

func supportsTaskReview(r Reviewer) bool { _, ok := r.(TaskReviewer); return ok }
