package projectcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	testRootID = "0123456789abcdef0123456789abcdef"
	testSource = "https://github.com/example/repository.git"
	testPass   = "primary-password"
)

func TestEnsureCreatesMetadataOnlyGitRepository(t *testing.T) {
	base := t.TempDir()
	h := testHandler(t, base, testSource)
	request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}

	if got := call(h, request, testPass).Code; got != http.StatusNoContent {
		t.Fatalf("ensure status = %d, want 204", got)
	}
	if got := call(h, request, testPass).Code; got != http.StatusNoContent {
		t.Fatalf("idempotent ensure status = %d, want 204", got)
	}

	gitDir := filepath.Join(base, testRootID, testRootID, ".git")
	for _, path := range []string{"HEAD", "config", "objects", "refs"} {
		if _, err := os.Lstat(filepath.Join(gitDir, path)); err != nil {
			t.Fatalf("metadata %s is missing: %v", path, err)
		}
	}
	for _, path := range []string{"index", "logs", "objects/info/alternates"} {
		if _, err := os.Lstat(filepath.Join(gitDir, path)); !os.IsNotExist(err) {
			t.Fatalf("metadata-only repository unexpectedly contains %s", path)
		}
	}

	worktree := filepath.Join(base, testRootID, testRootID)
	command := exec.Command("git", "-C", worktree, "rev-parse", "--show-toplevel")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse failed: %v: %s", err, output)
	}
	got, err := filepath.EvalSymlinks(strings.TrimSpace(string(output)))
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Git worktree root = %q, want %q", got, want)
	}
	command = exec.Command("git", "-C", worktree, "config", "--local", "--get", "remote.origin.url")
	output, err = command.CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != testSource {
		t.Fatalf("Git origin = %q, err = %v; want %q", output, err, testSource)
	}
}

func TestEnsureConcurrentRequestsPublishOneRepository(t *testing.T) {
	base := t.TempDir()
	h := testHandler(t, base, testSource)
	request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}

	const callers = 16
	var wg sync.WaitGroup
	errs := make(chan int, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- call(h, request, testPass).Code
		}()
	}
	wg.Wait()
	close(errs)
	for got := range errs {
		if got != http.StatusNoContent {
			t.Fatalf("concurrent ensure status = %d, want 204", got)
		}
	}
	if _, err := os.Stat(filepath.Join(base, testRootID, testRootID, ".git", "config")); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRejectsInvalidRequests(t *testing.T) {
	tests := []struct {
		name     string
		request  EnsureRequest
		password string
		source   []string
		method   string
		path     string
		body     string
		want     int
	}{
		{name: "unauthorized", request: EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}, password: "wrong", source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusUnauthorized},
		{name: "wrong username", request: EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}, password: "wrong-user", source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusUnauthorized},
		{name: "wrong method", request: EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}, password: testPass, source: []string{testSource}, method: http.MethodGet, path: Path, want: http.StatusMethodNotAllowed},
		{name: "wrong route", request: EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}, password: testPass, source: []string{testSource}, method: http.MethodPost, path: "/", want: http.StatusNotFound},
		{name: "uppercase root ID", request: EnsureRequest{RootID: strings.ToUpper(testRootID), Directory: "/data/worktrees/" + strings.ToUpper(testRootID) + "/" + strings.ToUpper(testRootID), Source: testSource}, password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusBadRequest},
		{name: "mismatched directory", request: EnsureRequest{RootID: testRootID, Directory: "/data/worktrees/abcdef/abcdef", Source: testSource}, password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusBadRequest},
		{name: "path traversal", request: EnsureRequest{RootID: "../" + testRootID, Directory: "/data/worktrees/../" + testRootID + "/" + testRootID, Source: testSource}, password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusBadRequest},
		{name: "unapproved origin", request: EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: "https://evil.invalid/repository.git"}, password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, want: http.StatusForbidden},
		{name: "invalid JSON", password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, body: "{", want: http.StatusBadRequest},
		{name: "unknown field", password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, body: `{"rootID":"` + testRootID + `","directory":"` + directoryForTest(t) + `","source":"` + testSource + `","extra":true}`, want: http.StatusBadRequest},
		{name: "multiple JSON values", password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, body: `{}` + `{}`, want: http.StatusBadRequest},
		{name: "oversized", password: testPass, source: []string{testSource}, method: http.MethodPost, path: Path, body: strings.Repeat(" ", maxRequestBytes+1) + `{}`, want: http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := testHandler(t, t.TempDir(), tt.source...)
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			if tt.body == "" {
				body, err := json.Marshal(tt.request)
				if err != nil {
					t.Fatal(err)
				}
				r.Body = http.NoBody
				r = httptest.NewRequest(tt.method, tt.path, strings.NewReader(string(body)))
			}
			if tt.name != "wrong username" {
				r.SetBasicAuth(Username, tt.password)
			} else {
				r.SetBasicAuth("opencode", tt.password)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, tt.want, w.Body.String())
			}
		})
	}
}

func TestEnsureRejectsDifferentRemoteAndSymlinkPaths(t *testing.T) {
	t.Run("different origin", func(t *testing.T) {
		base := t.TempDir()
		h := testHandler(t, base, testSource, "https://example.invalid/other.git")
		request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: "https://example.invalid/other.git"}
		if got := call(h, request, testPass).Code; got != http.StatusNoContent {
			t.Fatalf("initial ensure status = %d", got)
		}
		request.Source = testSource
		if got := call(h, request, testPass).Code; got != http.StatusConflict {
			t.Fatalf("different origin status = %d, want 409", got)
		}
	})
	t.Run("outer symlink", func(t *testing.T) {
		base := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(base, testRootID)); err != nil {
			t.Fatal(err)
		}
		h := testHandler(t, base, testSource)
		request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}
		if got := call(h, request, testPass).Code; got != http.StatusConflict {
			t.Fatalf("symlink path status = %d, want 409", got)
		}
		if _, err := os.Lstat(filepath.Join(outside, testRootID)); !os.IsNotExist(err) {
			t.Fatalf("symlink target was modified: %v", err)
		}
	})
	t.Run("nonrepository metadata conflict", func(t *testing.T) {
		base := t.TempDir()
		gitDir := filepath.Join(base, testRootID, testRootID, ".git")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("unrelated"), 0o644); err != nil {
			t.Fatal(err)
		}
		h := testHandler(t, base, testSource)
		request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}
		if got := call(h, request, testPass).Code; got != http.StatusConflict {
			t.Fatalf("invalid metadata status = %d, want 409", got)
		}
	})
}

func TestEnsureHonorsCanceledContext(t *testing.T) {
	h := testHandler(t, t.TempDir(), testSource)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := EnsureRequest{RootID: testRootID, Directory: directoryForTest(t), Source: testSource}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, Path, strings.NewReader(string(body)))
	r.SetBasicAuth(Username, testPass)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestTimeout {
		t.Fatalf("canceled request status = %d, want 408", w.Code)
	}
}

func TestDirectory(t *testing.T) {
	got, ok := Directory(testRootID)
	if !ok || got != "/data/worktrees/"+testRootID+"/"+testRootID {
		t.Fatalf("Directory(%q) = (%q, %t)", testRootID, got, ok)
	}
	for _, id := range []string{"", "../" + testRootID, strings.ToUpper(testRootID), testRootID[:31], testRootID + "0"} {
		if got, ok := Directory(id); ok {
			t.Errorf("Directory(%q) unexpectedly accepted %q", id, got)
		}
	}
}

func directoryForTest(t *testing.T) string {
	t.Helper()
	dir, ok := Directory(testRootID)
	if !ok {
		t.Fatal("test root ID is invalid")
	}
	return dir
}

func testHandler(t *testing.T, base string, sources ...string) http.Handler {
	t.Helper()
	h, err := newHandler(Config{Password: testPass, Sources: sources}, base)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func call(h http.Handler, request EnsureRequest, password string) *httptest.ResponseRecorder {
	body, err := json.Marshal(request)
	if err != nil {
		panic(fmt.Sprintf("marshal test request: %v", err))
	}
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(string(body)))
	r.SetBasicAuth(Username, password)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
