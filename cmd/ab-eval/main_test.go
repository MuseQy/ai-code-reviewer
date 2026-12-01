package main

import (
	"testing"

	"ai-code-reviewer/internal/github"
)

func TestBuiltinEvalDatasetValidPatches(t *testing.T) {
	cases := builtinDataset()
	if len(cases) < 8 {
		t.Fatalf("expected >=8 cases, got %d", len(cases))
	}
	for _, tc := range cases {
		for _, f := range tc.Changes.Files {
			if _, _, err := github.ParsePatch(f.Patch); err != nil {
				t.Fatalf("case=%s file=%s invalid patch: %v", tc.ID, f.Path, err)
			}
		}
	}
}
