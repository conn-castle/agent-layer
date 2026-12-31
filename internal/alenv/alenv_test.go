package alenv

import "testing"

func TestPathWithin(t *testing.T) {
	for _, tc := range []struct {
		dir, path string
		want      bool
	}{
		{"", "/a", false}, {"/a", "", false}, {"/a/b", "/a/b", true}, {"/a/b", "/a/b/c", true},
		{"/a/b", "/a/bc", false}, {"/a/b", "/a/b/../c", false}, {"/", "/a", true},
		{".agent-layer/tmp", ".agent-layer/tmp/runs", true}, {"/a", "rel", false},
	} {
		if got := PathWithin(tc.dir, tc.path); got != tc.want {
			t.Errorf("PathWithin(%q, %q) = %v, want %v", tc.dir, tc.path, got, tc.want)
		}
	}
}
