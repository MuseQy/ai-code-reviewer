// Package tokenreview 在普通 Reviewer 外增加过滤、预算、分块与计量。
// Planner 为纯计算规划器：不读环境变量、不联网、不修改原始 Diff。
package tokenreview

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
)

const PolicyVersion = "filter-hunk-v1"

type Options struct {
	ContextWindow  int // 配置的上下文预算，需按实际模型核对。
	MaxOutput      int // 必须与实际 HTTP 请求的输出上限一致。
	SafetyMargin   int // 为估算误差预留空间。
	MaxChunks      int // 每次执行的最大调用数；重试会再次消耗预算。
	MaxTotalPrompt int // 所有块的估算输入总量，防止小块重复指令造成放大。
	Filter         bool
	Estimator      string // 可选：估算器标识（char-class-v2 或 byte-v1）。
}

func (o Options) Validate() error {
	if o.ContextWindow < 1 || o.ContextWindow > 2_000_000 || o.MaxOutput < 1 || o.MaxOutput >= o.ContextWindow || o.SafetyMargin < 0 || o.SafetyMargin >= o.ContextWindow-o.MaxOutput || o.MaxChunks < 1 || o.MaxChunks > 32 || o.MaxTotalPrompt < 1 || o.MaxTotalPrompt > 4_000_000 {
		return fmt.Errorf("invalid token budgets: input + output + safety must fit context; chunks 1..32")
	}
	if o.Estimator != "" && o.Estimator != "char-class-v2" && o.Estimator != "byte-v1" {
		return fmt.Errorf("invalid token estimator: must be char-class-v2 or byte-v1")
	}
	return nil
}

type Estimator func(model.ReviewInput) (int, error)

type Planner struct {
	Options       Options
	Estimate      Estimator
	EstimatorName string
}
type Plan struct {
	Inputs        []model.ReviewInput
	Estimates     []int
	FilteredInput model.ReviewInput
	Metrics       model.Optimization
}

// Plan 先生成完整计划，全部通过才允许调用 LLM。超限整次拒绝，不只审前几块。
// 以完整 hunk 为最小单元，保留删除行/上下文/原始新行号，不用任意字节切片破坏 UTF-8。
// 单个 hunk 太大时明确失败；函数/AST 分块是后续迭代点。
func (p Planner) Plan(input model.ReviewInput) (Plan, error) {
	plan := Plan{Inputs: []model.ReviewInput{}, Estimates: []int{}, Metrics: model.Optimization{PolicyVersion: PolicyVersion, Estimator: p.EstimatorName, Skipped: []model.SkippedFile{}}}
	if err := p.Options.Validate(); err != nil {
		return plan, err
	}
	if p.Estimate == nil || p.EstimatorName == "" {
		return plan, fmt.Errorf("estimator is required")
	}
	budget := p.Options.ContextWindow - p.Options.MaxOutput - p.Options.SafetyMargin
	plan.Metrics.ContextWindow = p.Options.ContextWindow
	plan.Metrics.OutputLimit = p.Options.MaxOutput
	plan.Metrics.SafetyMargin = p.Options.SafetyMargin
	plan.Metrics.MaxChunks = p.Options.MaxChunks
	plan.Metrics.MaxTotalPrompt = p.Options.MaxTotalPrompt
	baseline, err := p.Estimate(input)
	if err != nil {
		return plan, err
	}
	plan.Metrics.BaselineEstimated = baseline
	appendChunk := func(chunk model.ReviewInput) error {
		n, err := p.Estimate(chunk)
		if err != nil {
			return err
		}
		if n < 0 || n > budget || len(plan.Inputs) >= p.Options.MaxChunks || n > p.Options.MaxTotalPrompt-plan.Metrics.PlannedEstimated {
			return fmt.Errorf("%w: chunk or total token estimate exceeds budget", model.ErrTokenBudget)
		}
		plan.Inputs = append(plan.Inputs, chunk)
		plan.Estimates = append(plan.Estimates, n)
		plan.Metrics.PlannedEstimated += n
		return nil
	}
	if input.Changes == nil {
		// 手动代码保留原始编号，不偷偷丢弃长代码。超预算时要求用户改用 Diff 或缩小输入。
		plan.FilteredInput = input
		plan.Metrics.FilteredEstimated = baseline
		if err := appendChunk(input); err != nil {
			return plan, err
		}
		plan.Metrics.ChunkCount = 1
		return plan, nil
	}
	filtered := model.ChangeSet{MergeBaseSHA: input.Changes.MergeBaseSHA, Files: []model.ChangedFile{}, Skipped: []model.SkippedFile{}}
	plan.Metrics.Skipped = append(plan.Metrics.Skipped, input.Changes.Skipped...)
	files := append([]model.ChangedFile(nil), input.Changes.Files...) // 复制切片后排序，不能改数据库快照。
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	seen := map[string]bool{}
	for _, file := range files {
		if seen[file.Path] {
			return plan, model.ErrDiffLimit
		}
		seen[file.Path] = true
		if p.Options.Filter {
			if reason := filterReason(file); reason != "" {
				plan.Metrics.Skipped = append(plan.Metrics.Skipped, model.SkippedFile{Path: file.Path, Reason: reason})
				continue
			}
		}
		// 再验证一次：Planner 不信任外部提供的 AddedLines，始终从 patch 重新推导。
		added, _, err := github.ParsePatch(file.Patch)
		if err != nil {
			return plan, err
		}
		if len(added) == 0 {
			plan.Metrics.Skipped = append(plan.Metrics.Skipped, model.SkippedFile{Path: file.Path, Reason: "no_added_lines"})
			continue
		}
		file.AddedLines = added
		filtered.Files = append(filtered.Files, file)
	}
	if len(filtered.Files) == 0 {
		return plan, nil
	} // 全部被过滤时零调用，仍返回明确范围。
	filteredInput := input
	filteredInput.Changes = &filtered
	plan.FilteredInput = filteredInput
	plan.Metrics.FilteredEstimated, err = p.Estimate(filteredInput)
	if err != nil {
		return plan, err
	}
	current := model.ChangeSet{MergeBaseSHA: filtered.MergeBaseSHA, Files: []model.ChangedFile{}, Skipped: []model.SkippedFile{}}
	for _, file := range filtered.Files {
		for _, hunk := range splitHunks(file.Patch) {
			unit := file
			unit.Patch = hunk
			unit.AddedLines, _, err = github.ParsePatch(hunk)
			if err != nil {
				return plan, err
			}
			// 删除-only hunk 仍保留作上下文，不伪造新增行；该块可以有空 added_lines。
			candidate := appendFile(current, unit)
			candidateInput := input
			candidateInput.Changes = &candidate
			n, err := p.Estimate(candidateInput)
			if err != nil {
				return plan, err
			}
			if n > budget && len(current.Files) > 0 {
				chunkSet := current
				chunk := input
				chunk.Changes = &chunkSet
				if err := appendChunk(chunk); err != nil {
					return plan, err
				}
				current = model.ChangeSet{MergeBaseSHA: filtered.MergeBaseSHA, Files: []model.ChangedFile{}, Skipped: []model.SkippedFile{}}
				candidate = appendFile(current, unit)
			}
			current = candidate // 每次重新分配文件切片，不与已经保存的块共享可变底层数组。
		}
	}
	if len(current.Files) > 0 {
		chunk := input
		chunk.Changes = &current
		if err := appendChunk(chunk); err != nil {
			return plan, err
		}
	}
	plan.Metrics.ChunkCount = len(plan.Inputs)
	return plan, nil
}

func splitHunks(patch string) []string {
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var hunks []string
	start := 0
	for i, line := range lines {
		if i > 0 && strings.HasPrefix(line, "@@") {
			hunks = append(hunks, strings.Join(lines[start:i], "\n"))
			start = i
		}
	}
	return append(hunks, strings.Join(lines[start:], "\n"))
}

func appendFile(set model.ChangeSet, file model.ChangedFile) model.ChangeSet {
	set.Files = append([]model.ChangedFile(nil), set.Files...)
	n := len(set.Files)
	if n > 0 && set.Files[n-1].Path == file.Path {
		last := &set.Files[n-1]
		last.Patch += "\n" + file.Patch
		last.AddedLines = append(append([]int(nil), last.AddedLines...), file.AddedLines...)
	} else {
		set.Files = append(set.Files, file)
	}
	return set
}

func filterReason(file model.ChangedFile) string {
	for _, component := range strings.Split(strings.ReplaceAll(file.Path, "\\", "/"), "/") {
		if component == "vendor" || component == "node_modules" {
			return "dependency_directory"
		}
	}
	base := path.Base(file.Path)
	if base == "go.sum" || base == "package-lock.json" || base == "yarn.lock" || base == "pnpm-lock.yaml" || strings.HasSuffix(base, ".lock") {
		return "lockfile"
	}
	if strings.HasSuffix(base, ".json") {
		return "json_policy"
	} // 策略选择，不代表 JSON 没有安全风险。
	if strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, "_generated.go") || strings.HasSuffix(base, ".generated.go") {
		return "generated_filename"
	}
	// 不根据 patch 中任意一句 DO NOT EDIT 丢弃整个文件，避免普通字符串/恶意注释诱导过滤。
	return ""
}
