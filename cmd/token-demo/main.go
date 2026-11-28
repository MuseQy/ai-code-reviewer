// token-demo 是零外部依赖实验：真实运行规划器与 DemoReviewer，不发送 HTTP、不花模型费用。
package main

import (
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	file := flag.String("input", "examples/token-diff.json", "本地 ChangeSet JSON，最大 2 MiB")
	window := flag.Int("context", 6000, "估算上下文预算")
	filter := flag.Bool("filter", true, "启用文件过滤")
	flag.Parse()
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 2*1024*1024+1))
	if err != nil {
		return err
	}
	if len(data) > 2*1024*1024 {
		return fmt.Errorf("input exceeds 2 MiB")
	}
	var changes model.ChangeSet
	if err := json.Unmarshal(data, &changes); err != nil {
		return err
	}
	runner := tokenreview.Runner{Planner: tokenreview.Planner{
		Options:  tokenreview.Options{ContextWindow: *window, MaxOutput: 1024, SafetyMargin: 512, MaxChunks: 32, MaxTotalPrompt: 200000, Filter: *filter},
		Estimate: reviewer.EstimatePrompt, EstimatorName: "byte-v1",
	}, Next: reviewer.NewDemo(), FinalizeTimeout: time.Second}
	result, err := runner.Review(context.Background(), model.ReviewInput{Language: "diff", Changes: &changes})
	if err != nil {
		return err
	}
	out := struct {
		Notice                    string             `json:"notice"`
		EstimatedReductionPercent float64            `json:"estimated_input_reduction_percent"`
		Result                    model.ReviewResult `json:"result"`
	}{Notice: "合成样本；仅比较 byte-v1 估算输入，不代表真实 Token 节省、审查质量或费用。", Result: result}
	m := result.Metadata.Optimization
	if m.BaselineEstimated > 0 {
		out.EstimatedReductionPercent = 100 * float64(m.BaselineEstimated-m.PlannedEstimated) / float64(m.BaselineEstimated)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(out)
}
