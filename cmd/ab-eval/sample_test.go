package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

// 验收报告中的输入指纹必须可以用当前样例离线重建。按当时的策略回放，不向供应商重发请求。
func TestPublishedSample(t *testing.T) {
	const path = "../../docs/quality-sample.json"
	cases := builtinDataset()
	if err := validate(cases); err != nil {
		t.Fatal(err)
	}
	byID := map[string]evalCase{}
	for _, c := range cases {
		byID[c.ID] = c
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved experiment
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	replay, err := rescore(path, cases)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.MarshalIndent(replay, "", "  ")
	if err != nil || !bytes.Equal(bytes.TrimSpace(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))), encoded) || len(saved.Groups) != 4 {
		t.Fatal("published scores drifted")
	}
	for _, g := range saved.Groups {
		if len(g.Rows) != 8 {
			t.Fatalf("missing sample in %s", g.ID)
		}
		r := tokenreview.Runner{
			Next: reviewer.NewDemo(), FinalizeTimeout: time.Second,
			Planner: tokenreview.Planner{
				Options:  tokenreview.Options{ContextWindow: 32768, MaxOutput: saved.MaxOutput, SafetyMargin: 512, MaxTotalPrompt: 200000, MaxChunks: 16, Filter: g.ID != "A"},
				Estimate: reviewer.EstimateTokens, EstimatorName: "char-class-v2",
			},
		}
		if g.ID == "C" || g.ID == "D" {
			policy := tokenreview.DefaultRoutingPolicy()
			policy.Enabled = true
			r.Routing = &tokenreview.RoutingRunnerOptions{Policy: policy, Cheap: tokenreview.TierTarget{Reviewer: reviewer.NewDemo()}, Flagship: tokenreview.TierTarget{Reviewer: reviewer.NewDemo()}}
		}
		for _, v := range g.Rows {
			tc := byID[v.ID]
			if g.ID == "D" {
				r.ContextTokens = saved.ContextTokens
				r.ContextSource = fixtureSource(tc.Files)
			}
			dry := runCase(&r, tc, true, nil)
			if len(dry.Calls) != 1 || len(v.Calls) != 1 || dry.Calls[0].InputSHA != v.Calls[0].InputSHA || dry.Calls[0].Tier != v.Calls[0].Tier || !reflect.DeepEqual(dry.Retrieval, v.Retrieval) {
				t.Fatalf("cannot reproduce input for %s/%s", g.ID, v.ID)
			}
			for _, prior := range v.RateLimited {
				if prior.Status != "failed" || prior.Usage != nil || prior.InputSHA != dry.Calls[0].InputSHA {
					t.Fatalf("unexpected attempt for %s/%s", g.ID, v.ID)
				}
			}
		}
	}
}

// TestPublishedAgentSample 验收已保存的 C/D/E 真实对照报告可按当前 38 例数据集离线无漂移重算。
func TestPublishedAgentSample(t *testing.T) {
	const path = "../../docs/agent-eval-sample.json"
	cases := builtinDataset()
	if err := validate(cases); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := rescore(path, cases)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.MarshalIndent(replay, "", "  ")
	if err != nil || !bytes.Equal(bytes.TrimSpace(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))), encoded) || len(replay.Groups) != 3 {
		t.Fatal("published agent sample drifted")
	}
	for _, g := range replay.Groups {
		if len(g.Rows) != 14 || g.Summary.Success != 14 {
			t.Fatalf("unexpected group %s summary: %+v", g.ID, g.Summary)
		}
		if g.ID == "E" && (g.Summary.Agent == nil || g.Summary.Agent.ToolCalls == 0 || g.Summary.Agent.Rounds == 0) {
			t.Fatalf("missing agent summary: %+v", g.Summary.Agent)
		}
	}
}
