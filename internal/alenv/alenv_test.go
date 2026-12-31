package alenv

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestNoNetworkAndCacheDir(t *testing.T) {
	t.Setenv(EnvNoNetwork, " ")
	if NoNetwork() {
		t.Fatal("whitespace-only AL_NO_NETWORK should be false")
	}
	t.Setenv(EnvNoNetwork, "1")
	if !NoNetwork() {
		t.Fatal("non-empty AL_NO_NETWORK should be true")
	}
	failCache := func() (string, error) { return "", errors.New("boom") }
	if got, err := CacheDirWith(func(string) string { return " /custom " }, failCache); err != nil || got != "/custom" {
		t.Fatalf("override = (%q, %v)", got, err)
	}
	if got, err := CacheDirWith(func(string) string { return "" }, func() (string, error) { return "/u/.cache", nil }); err != nil || got != filepath.Join("/u/.cache", "agent-layer") {
		t.Fatalf("default = (%q, %v)", got, err)
	}
	if _, err := CacheDirWith(func(string) string { return "" }, failCache); err == nil {
		t.Fatal("expected userCacheDir error")
	}
}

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
