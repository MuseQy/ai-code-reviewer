package main

import (
	"fmt"
	"regexp"
	"strings"

	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
)

// 每条标注对应一个缺陷。Pattern 是对问题描述（不含建议）的中英文判据。
type target struct {
	Kind     string `json:"kind"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Severity string `json:"severity"`
	Pattern  string `json:"pattern"`
}

type counts struct {
	TP        int `json:"tp"`
	FP        int `json:"fp"`
	FN        int `json:"fn"`
	HighTP    int `json:"high_tp"`
	HighTotal int `json:"high_total"`
	Semantic  int `json:"same_file_and_description"`
}

type quality struct {
	counts
	Precision    *float64 `json:"precision"`
	Recall       *float64 `json:"recall"`
	F1           *float64 `json:"f1"`
	HighRecall   *float64 `json:"high_recall"`
	LineAccuracy *float64 `json:"line_accuracy"`
}

func fraction(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

func (c counts) metrics() quality {
	return quality{c, fraction(c.TP, c.TP+c.FP), fraction(c.TP, c.TP+c.FN), fraction(2*c.TP, 2*c.TP+c.FP+c.FN), fraction(c.HighTP, c.HighTotal), fraction(c.TP, c.Semantic)}
}

func (c *counts) add(v counts) {
	c.TP += v.TP
	c.FP += v.FP
	c.FN += v.FN
	c.HighTP += v.HighTP
	c.HighTotal += v.HighTotal
	c.Semantic += v.Semantic
}

func validate(cases []evalCase) error {
	if len(cases) == 0 {
		return fmt.Errorf("empty dataset")
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		if strings.TrimSpace(tc.ID) == "" || seen[tc.ID] || tc.Targets == nil || len(tc.Changes.Files) == 0 {
			return fmt.Errorf("case %q: unique id, files and targets required (use [] for clean cases)", tc.ID)
		}
		seen[tc.ID] = true
		paths := map[string]bool{}
		for i, f := range tc.Changes.Files {
			added, _, err := github.ParsePatch(f.Patch)
			if err != nil || f.Path == "" || paths[f.Path] {
				return fmt.Errorf("%s: invalid patch or path %q", tc.ID, f.Path)
			}
			paths[f.Path] = true
			tc.Changes.Files[i].AddedLines = added
		}
		for _, t := range tc.Targets {
			re, err := regexp.Compile("(?i)" + t.Pattern)
			if t.Kind == "" || !tc.Changes.AllowsLocation(t.File, t.Line) || err != nil || re.MatchString("") || (t.Severity != "high" && t.Severity != "medium" && t.Severity != "low") {
				return fmt.Errorf("%s: invalid target %q (check severity, added line and pattern)", tc.ID, t.Kind)
			}
		}
	}
	return nil
}

// 最大二分匹配，避免一个 issue 同时命中多个标注，或宽泛规则先占用唯一可行的配对。
func match(labels []target, issues []model.Issue, strict bool) map[int]int {
	edges := make([][]int, len(labels))
	for i, label := range labels {
		re := regexp.MustCompile("(?i)" + label.Pattern)
		for j, issue := range issues {
			if label.File == issue.File && (!strict || label.Line == issue.Line) && re.MatchString(issue.Message) {
				edges[i] = append(edges[i], j)
			}
		}
	}
	owners := map[int]int{}
	var visit func(int, map[int]bool) bool
	visit = func(i int, seen map[int]bool) bool {
		for _, j := range edges[i] {
			if seen[j] {
				continue
			}
			seen[j] = true
			if prev, ok := owners[j]; !ok || visit(prev, seen) {
				owners[j] = i
				return true
			}
		}
		return false
	}
	for i := range labels {
		visit(i, map[int]bool{})
	}
	return owners
}

func score(labels []target, issues []model.Issue) (counts, map[int]int) {
	hits := match(labels, issues, true)
	c := counts{TP: len(hits), FP: len(issues) - len(hits), FN: len(labels) - len(hits), Semantic: len(match(labels, issues, false))}
	for _, t := range labels {
		if t.Severity == "high" {
			c.HighTotal++
		}
	}
	for _, i := range hits {
		if labels[i].Severity == "high" {
			c.HighTP++
		}
	}
	return c, hits
}
