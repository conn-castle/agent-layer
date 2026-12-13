package projectpaths

import (
	"strings"
	"testing"
)

func TestCheckRepoGitignoreDirectChildRuns(t *testing.T) {
	const (
		working   = ".agent-layer/working"
		cache     = ".agent-layer/cache"
		worktrees = ".agent-layer/worktrees"
		runs      = ".agent-layer/runs"
		base      = "/working\n/cache\n/worktrees/\n"
	)
	for _, tc := range []struct {
		name, content, want string
	}{
		{name: "slash pattern", content: base + "/runs\n"},
		{name: "directory pattern", content: base + "/runs/\n"},
		{name: "missing pattern", content: base, want: "runs/probe"},
		{name: "negated directory", content: base + "/runs\n!/runs/\n", want: "runs/probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRepoGitignore(tc.content, working, cache, worktrees, runs)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("check: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want substring %q", err, tc.want)
			}
		})
	}
}
