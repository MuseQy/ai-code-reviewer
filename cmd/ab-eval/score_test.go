package main

import (
	"context"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/repocontext"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

func TestTargetScoring(t *testing.T) {
	cases := builtinDataset()
	if err := validate(cases); err != nil || len(cases) != 38 {
		t.Fatalf("dataset: %v len=%d", err, len(cases))
	}
	labels := cases[2].Targets
	hit := model.Issue{File: labels[0].File, Line: 3, Message: "total 等于 0 时发生除零"}
	wrong := hit
	wrong.Message = "整数溢出"
	wrong.Suggestion = "另注意除零"
	other := hit
	other.File = "x.go"
	off := hit
	off.Line++
	for _, tc := range []struct {
		issues []model.Issue
		want   counts
	}{
		{[]model.Issue{wrong, other}, counts{FP: 2, FN: 1, HighTotal: 1}},
		{[]model.Issue{off}, counts{FP: 1, FN: 1, HighTotal: 1, Semantic: 1}},
		{[]model.Issue{hit, hit}, counts{TP: 1, FP: 1, HighTP: 1, HighTotal: 1, Semantic: 1}},
	} {
		got, _ := score(labels, tc.issues)
		if got != tc.want {
			t.Errorf("got %+v want %+v", got, tc.want)
		}
	}
	c, _ := score(nil, []model.Issue{hit})
	if c.FP != 1 || c.metrics().Recall != nil {
		t.Fatal(c)
	}
}

func TestBudgetStopsBeforeCall(t *testing.T) {
	l := evalLedger{budget: &spendingLimit{remaining: big.NewRat(1, 100)}}
	rec := model.CallRecord{Chunk: 1, Tier: "cheap", EstimatedPrompt: 1000, OutputLimit: 1000, Pricing: model.Pricing{Model: "m", Version: "v", InputPerMillion: "1", OutputPerMillion: "5"}}
	if err := l.BeginCall(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := l.BeginCall(context.Background(), rec); err == nil || !l.budget.stopped {
		t.Fatal("budget exceeded")
	}

	// 验证 Agent 多轮调用更新 EstimatedPrompt 后，FinishCall 按原始预扣额退款而非按放大后的估算退款。
	b := &spendingLimit{remaining: big.NewRat(1, 1)} // $1.00
	al := evalLedger{budget: b, agentRounds: 4}
	startRec := model.CallRecord{Chunk: 1, Tier: "cheap", EstimatedPrompt: 1000, OutputLimit: 1000, Pricing: model.Pricing{Model: "m", Version: "v", InputPerMillion: "10", OutputPerMillion: "20"}}
	if err := al.BeginCall(context.Background(), startRec); err != nil {
		t.Fatal(err)
	}
	endRec := startRec
	endRec.EstimatedPrompt = 9000 // Agent 结束时累计多轮估算远大于启动值
	endRec.Status = "succeeded"
	endRec.Metadata = model.ReviewMetadata{Provider: "openai-compatible", Model: "m", Usage: &model.TokenUsage{PromptTokens: 2000, CompletionTokens: 500, TotalTokens: 2500}}
	if err := al.FinishCall(context.Background(), endRec); err != nil {
		t.Fatal(err)
	}
	// 实际花费 = (2000*10 + 500*20) / 1e6 = $0.03，剩余预算必须精确等于 $0.97（不能被多退成 >$1.00）。
	wantRem := big.NewRat(97, 100)
	if b.remaining.Cmp(wantRem) != 0 {
		t.Fatalf("remaining=%s want=%s", b.remaining.FloatString(8), wantRem.FloatString(8))
	}
}

func TestMultiHopCasesSeparateStaticFromAgent(t *testing.T) {
	cases := builtinDataset()
	if err := validate(cases); err != nil {
		t.Fatal(err)
	}
	r := tokenreview.Runner{Next: demoAgentReviewer{next: reviewer.NewDemo()}, FinalizeTimeout: time.Second, Planner: tokenreview.Planner{
		Options:  tokenreview.Options{ContextWindow: 8192, MaxOutput: 1024, MaxChunks: 8, MaxTotalPrompt: 16000, Filter: true},
		Estimate: reviewer.EstimateTokens, EstimatorName: "char-class-v2",
	}}
	// pr-33..pr-38（下标 32..37）：每对在单跳静态 AST（D 组）下应生成完全一致的输入指纹（看不到第 2 跳），
	// 但第 2 跳证据存在于完整快照索引中，可供 Agent（E 组）多轮查询。
	for i := 32; i < 38; i += 2 {
		a, b := cases[i], cases[i+1]
		if len(a.Targets) != 1 || len(b.Targets) != 0 {
			t.Fatalf("bad multihop pair %s/%s", a.ID, b.ID)
		}
		r.Agent = agent.Options{}
		r.ContextTokens = 1500
		r.ContextSource = fixtureSource(a.Files)
		da := runCase(&r, a, true, nil)
		r.ContextSource = fixtureSource(b.Files)
		db := runCase(&r, b, true, nil)
		if len(da.Retrieval.Selected) != 1 || da.Calls[0].InputSHA != db.Calls[0].InputSHA {
			t.Fatalf("expected 1-hop static AST to produce identical input for %s/%s", a.ID, b.ID)
		}
		// 验证快照可构建完整索引，且 E 组离线演练能走通。
		idx, err := repocontext.Build(context.Background(), repocontext.Snapshot{Files: a.Files})
		if err != nil || idx.FileCount() != 3 {
			t.Fatalf("expected 3 indexed files for %s, err=%v count=%d", a.ID, err, idx.FileCount())
		}
		r.ContextTokens = 0
		r.Agent = agent.Options{Enabled: true, MaxRounds: 4, MaxTools: 6, MaxTokens: 100000}
		ea := runCase(&r, a, true, nil)
		if ea.Error != "" || ea.Agent == nil || ea.Agent.Rounds != 1 {
			t.Fatalf("dry-run E group failed for %s: %+v", a.ID, ea)
		}
	}
}

func TestOverlappingRulesAndReplay(t *testing.T) {
	labels := []target{{"a", "a.go", 2, "high", "alpha|beta"}, {"b", "a.go", 2, "medium", "alpha"}}
	messages := []model.Issue{{File: "a.go", Line: 2, Message: "alpha"}, {File: "a.go", Line: 2, Message: "beta"}}
	if got, _ := score(labels, messages); got.TP != 2 || got.HighTP != 1 {
		t.Fatal(got)
	}
	cases := builtinDataset()
	if err := validate(cases); err != nil {
		t.Fatal(err)
	}
	zero := cases[2]
	rec := experiment{Groups: []group{{ID: "C", Rows: []row{
		{ID: zero.ID, Labels: nil, Issues: []model.Issue{{File: zero.Targets[0].File, Line: 3, Message: "整数除零"}}},
		{ID: cases[8].ID, Error: "failure", Issues: []model.Issue{{Message: "ignored"}}},
	}}}}
	dest := filepath.Join(t.TempDir(), "results.json")
	if err := saveJSON(dest, rec); err != nil {
		t.Fatal(err)
	}
	final, err := rescore(dest, cases)
	if err != nil {
		t.Fatal(err)
	}
	s := final.Groups[0].Summary
	if s.Failed != 1 || s.Quality.TP != 1 || s.Quality.FN != 1 || *s.Quality.Recall != 0.5 {
		t.Fatal(s)
	}
	rec.DryRun = true
	if err := saveJSON(dest, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := rescore(dest, cases); err == nil {
		t.Fatal("demo given a quality score")
	}
}

func TestPairedCasesIsolateContext(t *testing.T) {
	cases := builtinDataset()
	if err := validate(cases); err != nil {
		t.Fatal(err)
	}
	r := tokenreview.Runner{Next: reviewer.NewDemo(), FinalizeTimeout: time.Second, Planner: tokenreview.Planner{
		Options:  tokenreview.Options{ContextWindow: 8192, MaxOutput: 1024, MaxChunks: 8, MaxTotalPrompt: 16000, Filter: true},
		Estimate: reviewer.EstimateTokens, EstimatorName: "char-class-v2",
	}}
	for i := 8; i < 20; i += 2 {
		a, b := cases[i], cases[i+1]
		if len(a.Targets) != 1 || len(b.Targets) != 0 || strings.Contains(a.Changes.Files[0].Patch, "//") {
			t.Fatal(a.ID)
		}
		r.ContextTokens = 0
		ca, cb := runCase(&r, a, true, nil), runCase(&r, b, true, nil)
		if ca.Calls[0].InputSHA != cb.Calls[0].InputSHA || ca.Counts != nil {
			t.Fatal("labels leaked", a.ID)
		}
		r.ContextTokens = 1500
		r.ContextSource = fixtureSource(a.Files)
		da := runCase(&r, a, true, nil)
		r.ContextSource = fixtureSource(b.Files)
		db := runCase(&r, b, true, nil)
		if len(da.Retrieval.Selected) != 1 || len(db.Retrieval.Selected) != 1 || da.Calls[0].InputSHA == db.Calls[0].InputSHA || da.Retrieval.Selected[0].Path != "pkg/store/policy.go" {
			t.Fatalf("expected different context for %s", a.ID)
		}
	}
}

func TestRejectInvalidLabels(t *testing.T) {
	for _, mode := range []string{"invalid regex", "missing labels", "non-added line", "duplicate id"} {
		cases := builtinDataset()
		switch mode {
		case "invalid regex":
			cases[2].Targets[0].Pattern = "["
		case "missing labels":
			cases[2].Targets = nil
		case "non-added line":
			cases[2].Targets[0].Line = 1
		case "duplicate id":
			cases[2].ID = cases[0].ID
		}
		if validate(cases) == nil {
			t.Fatal(mode)
		}
	}
}
