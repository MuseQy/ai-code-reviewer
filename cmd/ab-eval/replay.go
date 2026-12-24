package main

import (
	"encoding/json"
	"fmt"
	"os"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/tokenreview"
)

// rescore 只重放已记录的观察值。标注和规则来自当前数据集，忽略旧分数与汇总。
// 可以用 -cases 单独检查一个样例，不能把从未调用过的离线演练计为模型成绩。
func rescore(path string, cases []evalCase) (experiment, error) {
	var report experiment
	raw, err := os.ReadFile(path)
	if err != nil {
		return report, err
	}
	if err = json.Unmarshal(raw, &report); err != nil {
		return report, err
	}
	if report.DryRun || len(report.Groups) == 0 {
		return report, fmt.Errorf("需要真实评测报告")
	}
	for i := range report.Groups {
		g := &report.Groups[i]
		rows := map[string]row{}
		for _, v := range g.Rows {
			if _, ok := rows[v.ID]; ok {
				return report, fmt.Errorf("duplicate %s/%s", g.ID, v.ID)
			}
			rows[v.ID] = v
		}
		g.Rows = nil
		for _, tc := range cases {
			v, ok := rows[tc.ID]
			if !ok {
				continue
			}
			if v.Error != "" {
				v.Issues = nil
			}
			for _, issue := range v.Issues {
				if !tc.Changes.AllowsLocation(issue.File, issue.Line) {
					return report, fmt.Errorf("invalid issue location: %s/%s", g.ID, v.ID)
				}
			}
			for j := range v.Calls {
				c := &v.Calls[j]
				c.Cost = tokenreview.Cost(c.Price, model.ReviewMetadata{Provider: "openai-compatible", Model: c.Price.Model, Usage: c.Usage})
			}
			v.Labels = tc.Targets
			metrics, hits := score(tc.Targets, v.Issues)
			v.Counts = &metrics
			v.Matches = hits
			g.Rows = append(g.Rows, v)
		}
		if len(g.Rows) == 0 {
			return report, fmt.Errorf("no matching case in group %s", g.ID)
		}
		g.aggregate(false)
	}
	return report, nil
}
