package versiondispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/messages"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type partialTimeoutBody struct {
	wrote bool
}

func (b *partialTimeoutBody) Read(p []byte) (int, error) {
	if b.wrote {
		return 0, io.EOF
	}
	b.wrote = true
	n := copy(p, []byte("partial"))
	return n, &net.OpError{Op: "read", Net: "tcp", Err: &timeoutErr{}}
}

func (b *partialTimeoutBody) Close() error {
	return nil
}

func TestEnsureCachedBinary(t *testing.T) {
	// 1. Setup mock server
	version := "1.0.0"
	content := "binary-content"
	otherArch := "arm64"
	if runtime.GOARCH == otherArch {
		otherArch = "amd64"
	}
	linuxAsset := "al-linux-" + otherArch
	server := serveRelease(t, version, releaseFiles(content, hostAsset, linuxAsset))

	// 2. Setup cache dir
	cacheRoot := t.TempDir()

	// 3. Run test - First time (download)
	path, err := ensureCachedBinary(context.Background(), cacheRoot, version, io.Discard)
	if err != nil {
		t.Fatalf("ensureCachedBinary failed: %v", err)
	}

	// Verify file exists and content
	if _, err := os.Stat(path); err != nil {
		t.Errorf("binary not found at %s", path)
	}
	gotContent, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	if string(gotContent) != content {
		t.Errorf("content mismatch: got %q, want %q", string(gotContent), content)
	}

	t.Run("EnsureCachedBinaryForPlatform", func(t *testing.T) {
		t.Setenv(EnvCacheDir, cacheRoot)
		if _, err := EnsureCachedBinaryForPlatform(t.Context(), version, "windows", otherArch, io.Discard); err == nil {
			t.Fatal("expected unsupported OS error")
		}
		t.Setenv(EnvNoNetwork, "1")
		if _, err := EnsureCachedBinaryForPlatform(t.Context(), version, "linux", otherArch, io.Discard); err == nil || !strings.Contains(err.Error(), EnvNoNetwork) {
			t.Fatalf("expected %s error, got %v", EnvNoNetwork, err)
		}
		t.Setenv(EnvNoNetwork, "")
		path, err := EnsureCachedBinaryForPlatform(t.Context(), "v"+version, "linux", otherArch, io.Discard)
		if want := filepath.Join(cacheRoot, "versions", version, "linux-"+otherArch, linuxAsset); err != nil || path != want {
			t.Fatalf("path = %q, %v, want %q", path, err, want)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content { // #nosec G304 -- test cache path.
			t.Fatalf("cached content = %q, %v", data, err)
		}
	})

	// 4. Run test - Second time (cached)
	// Stop server to ensure we don't hit network
	server.Close()

	path2, err := ensureCachedBinary(context.Background(), cacheRoot, version, io.Discard)
	if err != nil {
		t.Fatalf("ensureCachedBinary cached failed: %v", err)
	}
	if path2 != path {
		t.Errorf("paths differ: %s vs %s", path2, path)
	}
}

func TestEnsureCachedBinary_Errors(t *testing.T) {
	binary := respond(http.StatusOK, "binary-content")
	serverError := respond(http.StatusInternalServerError, "")
	for _, tc := range []struct {
		name              string
		binary, checksums http.HandlerFunc
		noNetwork         string
		setup             func(binPath string) error
		want              string
	}{
		{name: "checksum mismatch", binary: binary, checksums: respond(http.StatusOK, "badchecksum "+hostAsset+"\n"), want: "checksum mismatch"},
		{name: "binary not found", want: "HTTP 404"},
		{name: "binary server error", binary: serverError, want: hostAsset + ": unexpected status 500"},
		{name: "binary connection closed", binary: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, want: hostAsset + ": "},
		{name: "checksums server error", binary: binary, checksums: serverError, want: "checksums.txt: unexpected status 500"},
		{name: "network disabled", noNetwork: "1", want: EnvNoNetwork},
		{name: "cache directory is a file", want: "check cached binary", setup: func(binPath string) error {
			platformDir := filepath.Dir(binPath)
			if err := os.MkdirAll(filepath.Dir(platformDir), 0o700); err != nil {
				return err
			}
			return os.WriteFile(platformDir, []byte("block"), 0o600)
		}},
		{name: "lock path is a directory", want: "open lock", setup: func(binPath string) error {
			return os.MkdirAll(binPath+".lock", 0o700)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNoNetwork, tc.noNetwork)
			serveRelease(t, "1.0.0", map[string]http.HandlerFunc{hostAsset: tc.binary, "checksums.txt": tc.checksums})
			cacheRoot := t.TempDir()
			if tc.setup != nil {
				require.NoError(t, tc.setup(cachedBinaryPath(cacheRoot, "1.0.0")))
			}
			_, err := ensureCachedBinaryWithSystem(t.Context(), &testSystem{}, cacheRoot, "1.0.0")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestEnsureCachedBinary_RaceCondition(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o644, 0o645, os.ModeDir | 0o755} {
		t.Run(mode.String(), func(t *testing.T) {
			cacheRoot := t.TempDir()
			fixture := cachedBinaryPath(cacheRoot, "1.0.0")
			if err := os.MkdirAll(filepath.Dir(fixture), 0o700); err != nil {
				t.Fatal(err)
			}
			if mode.IsDir() {
				err := os.Mkdir(fixture, mode.Perm())
				if err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(fixture, nil, mode); err != nil { // #nosec G306 -- executable cache fixture.
				t.Fatal(err)
			}
			calls := 0
			sys := &testSystem{StatFunc: func(name string) (os.FileInfo, error) {
				calls++
				if calls == 1 {
					return nil, os.ErrNotExist
				}
				return os.Stat(name) // #nosec G703 -- this test hook receives only release-cache paths under t.TempDir.
			}}
			path, err := ensureCachedBinaryWithSystem(context.Background(), sys, cacheRoot, "1.0.0")
			if (err != nil) != (mode != 0o755) || (err == nil && path != fixture) || (err != nil && path != "") || calls != 2 {
				t.Fatalf("path=%q err=%v stat calls=%d", path, err, calls)
			}
		})
	}
}

func TestEnsureCachedBinary_NoNetwork_Exists(t *testing.T) {
	t.Setenv(EnvNoNetwork, "1")
	cacheRoot := t.TempDir()
	binPath := writeCachedBinary(t, cacheRoot, "1.0.0")
	require.NoError(t, os.Rename(binPath, binPath+".target"))
	require.NoError(t, os.Symlink(filepath.Base(binPath)+".target", binPath))

	for _, mode := range []os.FileMode{0o755, 0o644, 0o645} {
		if err := os.Chmod(binPath, mode); err != nil {
			t.Fatal(err)
		}
		got, err := ensureCachedBinary(context.Background(), cacheRoot, "1.0.0", io.Discard)
		if (err != nil) != (mode != 0o755) || (err == nil && got != binPath) {
			t.Fatalf("mode=%v path=%q err=%v", mode, got, err)
		}
	}
}

func TestDownloadToFile_Errors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		binary    http.HandlerFunc
		transport http.RoundTripper
		maxBytes  string
		want      []string
	}{
		{name: "body shorter than declared", want: []string{"unexpected EOF"}, binary: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
		}},
		{name: "not found", want: []string{"HTTP 404", "Remediation", "al upgrade", ".agent-layer/al.version"}},
		{name: "timeout", transport: timeoutRoundTrip, want: []string{"timed out", "Remediation", "AL_NO_NETWORK"}},
		{name: "too large", binary: respond(http.StatusOK, "0123456789"), maxBytes: "5", want: []string{"response too large"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AL_MAX_DOWNLOAD_BYTES", tc.maxBytes)
			server := serveRelease(t, "1.0.0", map[string]http.HandlerFunc{hostAsset: tc.binary})
			sys := &testSystem{HTTPClientFunc: func() *http.Client { return &http.Client{Transport: tc.transport} }}
			err := downloadToFile(t.Context(), sys, server.URL+"/download/v1.0.0/"+hostAsset, downloadTestDestination(t), downloadLimitsWithSystem(sys))
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestFetchChecksum(t *testing.T) {
	for _, tc := range []struct {
		name      string
		checksums http.HandlerFunc
		transport http.RoundTripper
		want      string
		wantErr   []string
	}{
		{name: "current directory prefix", checksums: respond(http.StatusOK, "abcd1234 ./some-asset\n"), want: "abcd1234"},
		{name: "binary mode prefix", checksums: respond(http.StatusOK, "efgh5678 *some-asset\n"), want: "efgh5678"},
		{name: "blank and one-field lines", checksums: respond(http.StatusOK, "   \none-field\n"), wantErr: []string{"checksum for some-asset not found"}},
		{name: "asset not listed", checksums: respond(http.StatusOK, "hash1 other-asset\n"), wantErr: []string{"checksum for some-asset not found"}},
		{name: "server error", checksums: respond(http.StatusInternalServerError, ""), wantErr: []string{"unexpected status"}},
		{name: "not found", wantErr: []string{"HTTP 404", "Remediation"}},
		{name: "timeout", transport: timeoutRoundTrip, wantErr: []string{"timed out", "Remediation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveRelease(t, "1.0.0", map[string]http.HandlerFunc{"checksums.txt": tc.checksums})
			sys := &testSystem{HTTPClientFunc: func() *http.Client { return &http.Client{Transport: tc.transport} }}
			got, err := fetchChecksum(t.Context(), sys, "1.0.0", "some-asset", downloadLimitsWithSystem(sys))
			require.Equal(t, tc.want, got)
			if tc.wantErr == nil {
				require.NoError(t, err)
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestEnsureCachedBinaryWithSystem_ChecksumUsesProvidedSystemTimeout(t *testing.T) {
	files := releaseFiles("binary-content", hostAsset)
	checksums := files["checksums.txt"]
	files["checksums.txt"] = func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		checksums(w, r)
	}
	serveRelease(t, "1.0.0", files)

	t.Setenv("AL_DOWNLOAD_TIMEOUT", "1ns")
	sys := &testSystem{
		GetenvFunc: func(key string) string {
			if key == "AL_DOWNLOAD_TIMEOUT" {
				return "300ms"
			}
			return ""
		},
	}

	progressLookups := 0
	sys.StderrFunc = func() io.Writer { progressLookups++; return io.Discard }
	sys.FlockFunc = func(fd, how int) error {
		if progressLookups != 1 {
			t.Fatalf("expected progress writer before locking, got %d lookups", progressLookups)
		}
		return sys.RealSystem.Flock(fd, how)
	}
	cacheRoot := t.TempDir()
	for range 2 { // Download, then reuse the cached binary.
		if _, err := ensureCachedBinaryWithSystem(t.Context(), sys, cacheRoot, "1.0.0"); err != nil {
			t.Fatal(err)
		}
	}
	if progressLookups != 1 {
		t.Fatalf("cache hit requested progress writer: %d lookups", progressLookups)
	}
}

func TestCheckPlatform(t *testing.T) {
	tests := []struct {
		os      string
		arch    string
		wantErr bool
	}{
		{"darwin", "amd64", false},
		{"linux", "arm64", false},
		{"unknown", "amd64", true},
		{"darwin", "unknown", true},
	}
	for _, tt := range tests {
		_, _, err := checkPlatform(tt.os, tt.arch)
		if (err != nil) != tt.wantErr {
			t.Errorf("checkPlatform(%q, %q) error = %v, wantErr %v", tt.os, tt.arch, err, tt.wantErr)
		}
	}
}

func TestVerifyChecksum_HashMismatch(t *testing.T) {
	// Create a file with known content
	tmp := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(tmp, []byte("test content"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify with wrong checksum
	err := verifyChecksum(tmp, "wrongchecksum")
	if err == nil {
		t.Fatal("expected error for checksum mismatch")
	}
	if !strings.Contains(err.Error(), "checksum") {
		t.Errorf("unexpected error: %v", err)
	}
}

// timeoutRoundTrip simulates a network timeout.
var timeoutRoundTrip = roundTripperFunc(func(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &timeoutErr{}}
})

// timeoutErr satisfies net.Error with Timeout() == true.
type timeoutErr struct{}

func (e *timeoutErr) Error() string   { return "i/o timeout" }
func (e *timeoutErr) Timeout() bool   { return true }
func (e *timeoutErr) Temporary() bool { return true }

func TestEnsureCachedBinary_ProgressOutput(t *testing.T) {
	serveRelease(t, "1.0.0", releaseFiles("binary-content", hostAsset))
	var buf bytes.Buffer
	_, err := ensureCachedBinary(context.Background(), t.TempDir(), "1.0.0", &buf)
	require.NoError(t, err)
	require.Contains(t, buf.String(), "Downloading al v1.0.0")
	require.Contains(t, buf.String(), "Downloaded al v1.0.0")
}

func TestEnsureCachedBinary_NoProgressOnCacheHit(t *testing.T) {
	cacheRoot := t.TempDir()
	writeCachedBinary(t, cacheRoot, "1.0.0")
	var buf bytes.Buffer
	_, err := ensureCachedBinary(context.Background(), cacheRoot, "1.0.0", &buf)
	require.NoError(t, err)
	require.Empty(t, buf.String())
}

func TestRequestTimeout_ContextIdentity(t *testing.T) {
	for _, operation := range []string{"download", "checksum"} {
		for _, parentDeadline := range []bool{true, false} {
			name := "client_timeout"
			if parentDeadline {
				name = "parent_deadline"
			}
			t.Run(operation+"/"+name, func(t *testing.T) {
				url := fmt.Sprintf("%s/download/v1.0.0/checksums.txt", releaseBaseURL)
				var dest *os.File
				if operation == "download" {
					url = "https://example.invalid/file"
					dest = downloadTestDestination(t)
				}

				requests := 0
				sys := &testSystem{
					HTTPClientFunc: func() *http.Client {
						return &http.Client{
							Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
								requests++
								if err := req.Context().Err(); err != nil {
									t.Fatalf("context expired before request started: %v", err)
								}
								<-req.Context().Done()
								return nil, req.Context().Err()
							}),
						}
					},
					GetenvFunc: func(key string) string {
						if key == "AL_DOWNLOAD_TIMEOUT" && !parentDeadline {
							return "10ms"
						}
						return ""
					},
					SleepFunc: func(time.Duration) {
						if parentDeadline {
							t.Fatal("parent deadline scheduled a retry")
						}
					},
				}
				ctx := context.Background()
				if parentDeadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
					defer cancel()
				}

				var err error
				if operation == "download" {
					err = downloadToFile(ctx, sys, url, dest, downloadLimitsWithSystem(sys))
				} else {
					_, err = fetchChecksum(ctx, sys, "1.0.0", "some-asset", downloadLimitsWithSystem(sys))
				}
				if err == nil {
					t.Fatal("expected timeout error")
				}
				wantMessage := fmt.Sprintf(messages.DispatchDownloadTimeoutFmt, url)
				wantRequests := downloadRetryCount + 1
				if parentDeadline {
					wantMessage += ": " + context.DeadlineExceeded.Error()
					wantRequests = 1
				} else if ctx.Err() != nil {
					t.Fatalf("client timeout expired parent context: %v", ctx.Err())
				}
				if errors.Is(err, context.DeadlineExceeded) != parentDeadline {
					t.Fatalf("deadline identity = %v, want %v: %v", errors.Is(err, context.DeadlineExceeded), parentDeadline, err)
				}
				if err.Error() != wantMessage {
					t.Fatalf("error = %q, want %q", err, wantMessage)
				}
				if requests != wantRequests {
					t.Fatalf("requests = %d, want %d", requests, wantRequests)
				}
			})
		}
	}
}

func TestDownloadToFile_RetryReplacesContent(t *testing.T) {
	okResponse := func(body io.ReadCloser) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: body, Header: make(http.Header)}
	}
	for _, tc := range []struct {
		name  string
		first roundTripperFunc
	}{
		{name: "transient dial error", first: timeoutRoundTrip},
		{name: "partial body", first: func(*http.Request) (*http.Response, error) { return okResponse(&partialTimeoutBody{}), nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := 0
			sys := &testSystem{HTTPClientFunc: func() *http.Client {
				return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					attempt++
					if attempt == 1 {
						return tc.first(req)
					}
					return okResponse(io.NopCloser(strings.NewReader("ok"))), nil
				})}
			}}
			dest := downloadTestDestination(t)
			require.NoError(t, downloadToFile(t.Context(), sys, "https://example.invalid/file", dest, downloadLimitsWithSystem(sys)))
			require.Equal(t, 2, attempt)
			data, err := os.ReadFile(dest.Name())
			require.NoError(t, err)
			require.Equal(t, "ok", string(data), "retried content must replace partial bytes")
		})
	}
}

// cancelingTestSystem returns a system whose HTTP requests cancel ctx and then
// wait for their own context, failing the test if a retry is scheduled.
func cancelingTestSystem(t *testing.T, cancel context.CancelFunc, requests *int) *testSystem {
	t.Helper()
	return &testSystem{
		HTTPClientFunc: func() *http.Client {
			return &http.Client{
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					*requests++
					cancel()
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(5 * time.Second):
						return nil, errors.New("request context not canceled")
					}
				}),
			}
		},
		SleepFunc: func(time.Duration) { t.Fatal("canceled request waited to retry") },
	}
}

func TestFetchChecksum_CanceledRequestIsNotRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := 0
	sys := cancelingTestSystem(t, cancel, &requests)

	if _, err := fetchChecksum(ctx, sys, "1.0.0", "al-linux-amd64", downloadLimitsWithSystem(sys)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestEnsureCachedBinary_CanceledDownloadIsNotRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := 0
	sys := cancelingTestSystem(t, cancel, &requests)

	cacheDir := t.TempDir()
	path, err := ensureCachedBinaryWithSystem(ctx, sys, cacheDir, "1.0.0")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got path %q, err %v", path, err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
	entries, err := os.ReadDir(filepath.Dir(cachedBinaryPath(cacheDir, "1.0.0")))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".lock") {
			t.Fatalf("unexpected cache entry after canceled download: %s", entry.Name())
		}
	}
}

func TestDownloadTimeoutWithSystem(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "unset", raw: "", want: defaultDownloadTimeout},
		{name: "invalid", raw: "not-a-duration", want: defaultDownloadTimeout},
		{name: "zero", raw: "0s", want: defaultDownloadTimeout},
		{name: "negative", raw: "-1s", want: defaultDownloadTimeout},
		{name: "valid", raw: "45s", want: 45 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := &testSystem{
				GetenvFunc: func(key string) string {
					if key == "AL_DOWNLOAD_TIMEOUT" {
						return tt.raw
					}
					return ""
				},
			}
			if got := downloadTimeoutWithSystem(sys); got != tt.want {
				t.Fatalf("downloadTimeoutWithSystem() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCacheLockWaitTimeoutWithSystemCoversCompleteDownloadBudget(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "default", raw: "", want: 20*time.Minute + 5*time.Second},
		{name: "invalid fallback", raw: "invalid", want: 20*time.Minute + 5*time.Second},
		{name: "non-positive fallback", raw: "0s", want: 20*time.Minute + 5*time.Second},
		{name: "override", raw: "60s", want: 20*time.Minute + 5*time.Second},
		{name: "long stall", raw: "15m", want: time.Hour + 5500*time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := &testSystem{GetenvFunc: func(key string) string {
				if key == "AL_DOWNLOAD_TIMEOUT" {
					return tt.raw
				}
				return ""
			}}
			if got := cacheLockWaitTimeoutWithSystem(sys); got != tt.want {
				t.Fatalf("cacheLockWaitTimeoutWithSystem() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDownloadHTTPClientWithSystem_NoRequestTimeout(t *testing.T) {
	t.Parallel()
	for _, timeout := range []time.Duration{0, time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			transport := &http.Transport{}
			baseClient := &http.Client{Timeout: timeout, Transport: transport}
			sys := &testSystem{
				HTTPClientFunc: func() *http.Client { return baseClient },
				GetenvFunc:     func(string) string { return "90s" },
			}
			client := downloadHTTPClientWithSystem(sys)
			if client.Timeout != 0 {
				t.Fatalf("client timeout = %v, want 0", client.Timeout)
			}
			if (client == baseClient) != (timeout == 0) {
				t.Fatal("expected a client copy only when the base timeout is nonzero")
			}
			if baseClient.Timeout != timeout || client.Transport != transport {
				t.Fatal("base client was changed or transport was not preserved")
			}
		})
	}
	if defaultHTTPClient.Timeout != 0 {
		t.Fatalf("default client timeout = %v, want 0", defaultHTTPClient.Timeout)
	}
	if downloadHTTPClientWithSystem(&testSystem{HTTPClientFunc: func() *http.Client { return nil }}) != defaultHTTPClient {
		t.Fatal("expected fallback to the shared default client")
	}
}

func TestDownloadLimitsWithSystem(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw  string
		want downloadLimits
	}{
		{raw: "", want: downloadLimits{stall: 30 * time.Second, ceiling: 10 * time.Minute}},
		{raw: "90s", want: downloadLimits{stall: 90 * time.Second, ceiling: 10 * time.Minute}},
		{raw: "15m", want: downloadLimits{stall: 15 * time.Minute, ceiling: 30*time.Minute + 250*time.Millisecond}},
		{raw: "invalid", want: downloadLimits{stall: 30 * time.Second, ceiling: 10 * time.Minute}},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			sys := &testSystem{GetenvFunc: func(string) string { return tt.raw }}
			if got := downloadLimitsWithSystem(sys); got != tt.want {
				t.Fatalf("limits = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDownloadTimeoutBudgetsSaturate(t *testing.T) {
	t.Parallel()
	const maxDuration = time.Duration(math.MaxInt64)
	tests := []struct {
		name        string
		raw         string
		wantCeiling time.Duration
	}{
		{name: "ceiling multiplication", raw: "2000000h", wantCeiling: maxDuration},
		{name: "ceiling addition", raw: (maxDuration / 2).String(), wantCeiling: maxDuration},
		{name: "lock multiplication", raw: "1000000h", wantCeiling: 2000000*time.Hour + downloadRetryBackoff},
		// Twice this ceiling fits, but adding the lock headroom overflows.
		{name: "lock addition", raw: (maxDuration/4 - downloadRetryBackoff/2).String(), wantCeiling: maxDuration/2 - time.Nanosecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stall, err := time.ParseDuration(tt.raw)
			if err != nil {
				t.Fatalf("test timeout must parse: %v", err)
			}
			sys := &testSystem{GetenvFunc: func(key string) string {
				if key == "AL_DOWNLOAD_TIMEOUT" {
					return tt.raw
				}
				return ""
			}}
			want := downloadLimits{stall: stall, ceiling: tt.wantCeiling}
			if got := downloadLimitsWithSystem(sys); got != want {
				t.Errorf("limits = %v, want %v", got, want)
			}
			if got := cacheLockWaitTimeoutWithSystem(sys); got != maxDuration {
				t.Errorf("cache lock wait = %v, want %v", got, maxDuration)
			}
		})
	}
}

func downloadTestDestination(t *testing.T) *os.File {
	t.Helper()
	dest, err := os.Create(filepath.Join(t.TempDir(), "file")) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dest.Close() })
	return dest
}

func downloadServerTestSystem(server *httptest.Server) *testSystem {
	return &testSystem{
		HTTPClientFunc: func() *http.Client {
			return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.URL.Scheme = "http"
				req.URL.Host = server.Listener.Addr().String()
				return server.Client().Transport.RoundTrip(req)
			})}
		},
		GetenvFunc: func(string) string { return "" },
	}
}

func TestDownloadToFile_SlowSteadyStream(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		for i := 0; i < 8; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(60 * time.Millisecond):
			}
			_, _ = w.Write([]byte("chunk"))
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	sys := downloadServerTestSystem(server)
	sys.SleepFunc = func(time.Duration) { t.Fatal("steady stream scheduled a retry") }
	dest := downloadTestDestination(t)
	limits := downloadLimits{stall: 200 * time.Millisecond, ceiling: 2 * time.Second}
	if err := downloadToFile(context.Background(), sys, server.URL, dest, limits); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dest.Name())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != strings.Repeat("chunk", 8) || requests.Load() != 1 {
		t.Fatalf("data = %q, requests = %d", data, requests.Load())
	}
}

func TestDownloadBodyStall_TimeoutMessage(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"download", "checksum"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			cleanup := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				content := "partial-long"
				if requests.Add(1) > 1 {
					content = "ok"
				}
				_, _ = w.Write([]byte(content))
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-cleanup:
				}
			}))
			defer server.Close()
			defer close(cleanup)
			sys := downloadServerTestSystem(server)
			sleeps := 0
			sys.SleepFunc = func(d time.Duration) {
				sleeps++
				if d != downloadRetryBackoff {
					t.Fatalf("backoff = %v, want %v", d, downloadRetryBackoff)
				}
			}
			limits := downloadLimits{stall: 100 * time.Millisecond, ceiling: 2 * time.Second}
			url := server.URL
			var err error
			dest := downloadTestDestination(t)
			if operation == "download" {
				err = downloadToFile(context.Background(), sys, url, dest, limits)
				data, readErr := os.ReadFile(dest.Name())
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(data) != "ok" {
					t.Fatalf("retried content did not replace partial bytes: %q", data)
				}
			} else {
				url = fmt.Sprintf("%s/download/v1.0.0/checksums.txt", releaseBaseURL)
				_, err = fetchChecksum(context.Background(), sys, "1.0.0", "asset", limits)
			}
			if err == nil || err.Error() != fmt.Sprintf(messages.DispatchDownloadTimeoutFmt, url) {
				t.Fatalf("expected plain timeout message, got %v", err)
			}
			if errors.Is(err, context.DeadlineExceeded) || requests.Load() != 2 || sleeps != 1 {
				t.Fatalf("deadline identity = %v, requests = %d, sleeps = %d", errors.Is(err, context.DeadlineExceeded), requests.Load(), sleeps)
			}
		})
	}
}

func TestDownloadOperationCeiling(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"download", "checksum"} {
		for _, backoff := range []bool{false, true} {
			name := "steady_stream"
			if backoff {
				name = "during_backoff"
			}
			t.Run(operation+"/"+name, func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				cleanup := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if backoff {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					for {
						_, _ = w.Write([]byte("x"))
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
							return
						case <-cleanup:
							return
						case <-time.After(20 * time.Millisecond):
						}
					}
				}))
				defer server.Close()
				defer close(cleanup)
				sys := downloadServerTestSystem(server)
				sleeps := 0
				sys.SleepFunc = func(time.Duration) {
					sleeps++
					if !backoff {
						t.Fatal("ceiling expiry scheduled a retry")
					}
					time.Sleep(time.Second)
				}
				limits := downloadLimits{stall: time.Second, ceiling: 300 * time.Millisecond}
				url := server.URL
				var err error
				if operation == "download" {
					err = downloadToFile(context.Background(), sys, url, downloadTestDestination(t), limits)
				} else {
					url = fmt.Sprintf("%s/download/v1.0.0/checksums.txt", releaseBaseURL)
					_, err = fetchChecksum(context.Background(), sys, "1.0.0", "asset", limits)
				}
				if err == nil || err.Error() != fmt.Sprintf(messages.DispatchDownloadTimeoutFmt, url) {
					t.Fatalf("expected plain timeout message, got %v", err)
				}
				wantSleeps := 0
				if backoff {
					wantSleeps = 1
				}
				if errors.Is(err, context.DeadlineExceeded) || requests.Load() != 1 || sleeps != wantSleeps {
					t.Fatalf("deadline identity = %v, requests = %d, sleeps = %d", errors.Is(err, context.DeadlineExceeded), requests.Load(), sleeps)
				}
			})
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) {
	return f(p)
}

func TestDownloadBodyFailure_ParentContextIdentity(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"download", "checksum"} {
		for _, failure := range []string{"deadline", "stall_then_cancel", "cancel_with_read_error", "already_canceled"} {
			t.Run(operation+"/"+failure, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(context.Background())
				if failure == "deadline" {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
				}
				defer cancel()
				if failure == "already_canceled" {
					cancel()
				}
				requests := 0
				sys := &testSystem{
					HTTPClientFunc: func() *http.Client {
						return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
							requests++
							return &http.Response{
								StatusCode: http.StatusOK,
								Body: io.NopCloser(readerFunc(func([]byte) (int, error) {
									if failure == "cancel_with_read_error" {
										cancel()
										return 0, net.ErrClosed
									}
									<-req.Context().Done()
									if failure == "stall_then_cancel" {
										if !errors.Is(context.Cause(req.Context()), errDownloadStalled) {
											t.Fatal("expected stall before parent cancellation")
										}
										cancel()
									}
									return 0, context.Cause(req.Context())
								})),
							}, nil
						})}
					},
					SleepFunc:  func(time.Duration) { t.Fatal("parent context failure scheduled a retry") },
					GetenvFunc: func(string) string { return "" },
				}
				limits := downloadLimits{stall: 200 * time.Millisecond, ceiling: time.Second}
				if failure == "stall_then_cancel" {
					limits.stall = 20 * time.Millisecond
				}
				url := "https://example.invalid/file"
				genericFmt := messages.DispatchDownloadFailedFmt
				var err error
				if operation == "download" {
					err = downloadToFile(ctx, sys, url, downloadTestDestination(t), limits)
				} else {
					url = fmt.Sprintf("%s/download/v1.0.0/checksums.txt", releaseBaseURL)
					genericFmt = messages.DispatchReadFailedFmt
					if failure == "already_canceled" {
						genericFmt = messages.DispatchDownloadFailedFmt
					}
					_, err = fetchChecksum(ctx, sys, "1.0.0", "asset", limits)
				}
				wantIdentity := context.Canceled
				wantMessage := fmt.Errorf(genericFmt, url, context.Canceled).Error()
				if failure == "deadline" {
					wantIdentity = context.DeadlineExceeded
					wantMessage = fmt.Sprintf(messages.DispatchDownloadTimeoutFmt, url) + ": " + context.DeadlineExceeded.Error()
				}
				if !errors.Is(err, wantIdentity) || err.Error() != wantMessage {
					t.Fatalf("expected %v identity and message %q, got %v", wantIdentity, wantMessage, err)
				}
				wantRequests := 1
				if failure == "already_canceled" {
					wantRequests = 0
				}
				if requests != wantRequests {
					t.Fatalf("requests = %d, want %d", requests, wantRequests)
				}
			})
		}
	}
}
