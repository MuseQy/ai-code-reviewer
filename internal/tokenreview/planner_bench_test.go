package tokenreview_test

import (
	"fmt"
	"strings"
	"testing"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
)

func makeBenchPatch(hunks, addedPerHunk int) string {
	var b strings.Builder
	stride := addedPerHunk + 20
	for h := 0; h < hunks; h++ {
		if h > 0 {
			b.WriteByte('\n')
		}
		start := h*stride + 1
		fmt.Fprintf(&b, "@@ -%d,3 +%d,%d @@\n", start, start, addedPerHunk+2)
		b.WriteString(" func handle(ctx context.Context, id string) error {\n")
		b.WriteString("-    return nil\n")
		for i := 0; i < addedPerHunk; i++ {
			fmt.Fprintf(&b, "+    if err := checkStep(ctx, id, %d); err != nil { return err }\n", i)
		}
		b.WriteString(" }")
	}
	return b.String()
}

// makeAddedNoisePatch 构造合法的纯新增 unified diff，保证 Filter=false 时也能通过 ParsePatch 严格校验。
func makeAddedNoisePatch(lines int, prefix string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@", lines)
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "\n+%s-%04d integrity-sha512-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", prefix, i)
	}
	return b.String()
}

func makeBenchReviewInput() model.ReviewInput {
	return model.ReviewInput{
		Language: "diff",
		Changes: &model.ChangeSet{
			MergeBaseSHA: strings.Repeat("1", 40),
			Files: []model.ChangedFile{
				{Path: "internal/order/handler.go", Status: "modified", Patch: makeBenchPatch(4, 15)},
				{Path: "internal/order/service.go", Status: "modified", Patch: makeBenchPatch(4, 15)},
				{Path: "internal/order/validate.go", Status: "modified", Patch: makeBenchPatch(2, 10)},
				{Path: "go.sum", Status: "modified", Patch: makeAddedNoisePatch(80, "github.com/pkg/dep")},
				{Path: "yarn.lock", Status: "modified", Patch: makeAddedNoisePatch(80, "node-dep")},
				{Path: "vendor/lib/util.go", Status: "added", Patch: makeAddedNoisePatch(60, "// vendor line")},
				{Path: "api/v1/review.pb.go", Status: "modified", Patch: makeAddedNoisePatch(60, "// pb generated")},
				{Path: "configs/default.json", Status: "modified", Patch: makeAddedNoisePatch(20, `"item": "value",`)},
			},
			Skipped: []model.SkippedFile{},
		},
	}
}

var (
	benchPlanSink     int
	benchClassifySink string
)

func BenchmarkPlannerPlan(b *testing.B) {
	input := makeBenchReviewInput()
	cases := []struct {
		name          string
		filter        bool
		estimatorName string
		estimate      tokenreview.Estimator
	}{
		{name: "FilterOn_CharClassV2", filter: true, estimatorName: "char-class-v2", estimate: reviewer.EstimateTokens},
		{name: "FilterOff_CharClassV2", filter: false, estimatorName: "char-class-v2", estimate: reviewer.EstimateTokens},
		{name: "FilterOn_ByteV1", filter: true, estimatorName: "byte-v1", estimate: reviewer.EstimatePrompt},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			p := tokenreview.Planner{
				Options: tokenreview.Options{
					ContextWindow:  16384,
					MaxOutput:      1024,
					SafetyMargin:   512,
					MaxChunks:      16,
					MaxTotalPrompt: 200000,
					Filter:         tc.filter,
					Estimator:      tc.estimatorName,
				},
				Estimate:      tc.estimate,
				EstimatorName: tc.estimatorName,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				plan, err := p.Plan(input)
				if err != nil {
					b.Fatal(err)
				}
				benchPlanSink = plan.Metrics.PlannedEstimated + len(plan.Inputs)
			}
		})
	}
}

func BenchmarkClassify(b *testing.B) {
	policy := tokenreview.DefaultRoutingPolicy()
	policy.Enabled = true

	cases := []struct {
		name  string
		input model.ReviewInput
	}{
		{
			name:  "SimpleChange_Cheap",
			input: inputFiles(file("pkg/math/add.go", "@@ -1,3 +1,4 @@\n func Add(a, b int) int {\n-    return a\n+    if b == 0 { return a }\n+    return a + b\n }")),
		},
		{
			name:  "SensitivePath_Flagship",
			input: inputFiles(file("internal/auth/session.go", "@@ -1,2 +1,2 @@\n-return ok\n+return verifyToken(tok)\n }")),
		},
		{
			name:  "ConcurrencyRisk_Flagship",
			input: inputFiles(file("internal/cache/store.go", "@@ -1,2 +1,5 @@\n func refresh() {\n-    load()\n+    var mu sync.Mutex\n+    go func() { mu.Lock(); defer mu.Unlock(); load() }()\n }")),
		},
		{
			name:  "LargeMultiFile_Flagship",
			input: makeBenchReviewInput(),
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				decision := tokenreview.Classify(policy, tc.input, "cheap-model", "flagship-model")
				benchClassifySink = decision.InitialTier
			}
		})
	}
}
