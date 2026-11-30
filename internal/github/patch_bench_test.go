package github_test

import (
	"fmt"
	"strings"
	"testing"

	"ai-code-reviewer/internal/github"
)

func buildSyntheticPatch(hunks, addedPerHunk int) string {
	var b strings.Builder
	stride := addedPerHunk + 20
	for h := 0; h < hunks; h++ {
		if h > 0 {
			b.WriteByte('\n')
		}
		start := h*stride + 1
		// 每个 hunk 包含 1 行前上下文 + 1 行删除 + addedPerHunk 行新增 + 1 行后上下文
		// oldCount = 3, newCount = addedPerHunk + 2，保证绝对符合 unified diff 行数约束。
		fmt.Fprintf(&b, "@@ -%d,3 +%d,%d @@\n", start, start, addedPerHunk+2)
		b.WriteString(" func processItem(input string) error {\n")
		b.WriteString("-    return nil\n")
		for i := 0; i < addedPerHunk; i++ {
			fmt.Fprintf(&b, "+    if err := validateField(input, %d); err != nil { return err }\n", i)
		}
		b.WriteString(" }")
	}
	return b.String()
}

var benchParseSink int

func BenchmarkParsePatch(b *testing.B) {
	cases := []struct {
		name  string
		patch string
	}{
		{name: "Small_1Hunk_10Lines", patch: buildSyntheticPatch(1, 10)},
		{name: "Medium_5Hunks_100Lines", patch: buildSyntheticPatch(5, 20)},
		{name: "Large_20Hunks_400Lines", patch: buildSyntheticPatch(20, 20)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.patch)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				added, removed, err := github.ParsePatch(tc.patch)
				if err != nil {
					b.Fatal(err)
				}
				benchParseSink = len(added) + removed
			}
		})
	}
}
