package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecretIsRootScoped(t *testing.T) {
	first := Secret("master", "root-a")
	if first == "" || first != Secret("master", "root-a") {
		t.Fatal("root credential must be deterministic")
	}
	if first == Secret("master", "root-b") || first == Secret("other", "root-a") {
		t.Fatal("different roots and masters must not share credentials")
	}
}
func TestSignedWorkerBindingChecksPodExpiryAndReplay(t *testing.T) {
	signer := NewBindingSigner("coordinator master")
	newServer := func(podUID string) *Server {
		return &Server{data: t.TempDir(), binding: newBindingVerifier(podUID, signer.PublicKey())}
	}
	send := func(server *Server, binding Binding) ([]byte, *httptest.ResponseRecorder) {
		handler := server.handler()
		challenge := httptest.NewRecorder()
		handler.ServeHTTP(challenge, httptest.NewRequest(http.MethodGet, BindingPath, nil))
		binding.Challenge = challenge.Header().Get(BindingChallengeHeader)
		body, err := signer.Sign(binding)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, BindingPath, strings.NewReader(string(raw))))
		return raw, response
	}
	valid := Binding{RootID: "root-a", Role: "worker", Source: "https://git.example/repo", Password: Secret("master", "root-a"), PodUID: "pod-a", ExpiresAt: time.Now().Add(time.Minute)}
	server := newServer("pod-a")
	raw, response := send(server, valid)
	if response.Code != http.StatusNoContent || server.id != valid.RootID || server.source != valid.Source || server.password != valid.Password {
		t.Fatalf("valid binding status/state = %d, %q/%q; want bound worker", response.Code, server.id, server.source)
	}
	replay := httptest.NewRecorder()
	server.handler().ServeHTTP(replay, httptest.NewRequest(http.MethodPost, BindingPath, strings.NewReader(string(raw))))
	if replay.Code != http.StatusConflict {
		t.Fatalf("replay status = %d, want conflict", replay.Code)
	}
	wrongPod := valid
	wrongPod.PodUID = "pod-b"
	_, response = send(newServer("pod-a"), wrongPod)
	if response.Code != http.StatusConflict {
		t.Fatalf("wrong-Pod binding status = %d, want conflict", response.Code)
	}
	expired := valid
	expired.ExpiresAt = time.Now().Add(-time.Second)
	_, response = send(newServer("pod-a"), expired)
	if response.Code != http.StatusConflict {
		t.Fatalf("expired binding status = %d, want conflict", response.Code)
	}
	wrongRole := valid
	wrongRole.Role = "coordinator"
	_, response = send(newServer("pod-a"), wrongRole)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("wrong-role binding status = %d, want bad request", response.Code)
	}
}

func TestCheckoutResumesOnlyMatchingSourceAndIdentity(t *testing.T) {
	temp := t.TempDir()
	source := filepath.Join(temp, "origin")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, source, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(source, "README"), []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, source, "add", "README")
	gitEnv(t, source, "-c", "user.name=Worker", "-c", "user.email=worker@example.invalid", "commit", "--quiet", "-m", "initial")

	server := New()
	server.data = filepath.Join(temp, "data")
	if err := os.MkdirAll(server.data, 0755); err != nil {
		t.Fatal(err)
	}
	init := Init{ID: "full-root-id", Source: source}
	root, err := server.checkout(context.Background(), init)
	if err != nil {
		t.Fatal(err)
	}
	if root != filepath.Join(server.data, "source") {
		t.Fatalf("checkout path = %q", root)
	}
	if _, err := server.checkout(context.Background(), init); err != nil {
		t.Fatalf("matching persistent checkout was not resumed: %v", err)
	}

	sentinel := filepath.Join(root, "uncommitted-sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	wrongID := init
	wrongID.ID = "different-root-id"
	if _, err := server.checkout(context.Background(), wrongID); err == nil {
		t.Fatal("checkout accepted a different root identity")
	}
	if contents, err := os.ReadFile(sentinel); err != nil || string(contents) != "keep" {
		t.Fatalf("rejected checkout mutated existing data: contents=%q err=%v", contents, err)
	}
	wrongSource := init
	wrongSource.Source = filepath.Join(temp, "other-origin")
	if _, err := server.checkout(context.Background(), wrongSource); err == nil {
		t.Fatal("checkout accepted a different source")
	}
}



func TestWorkerListenerRequiresDerivedCredentialAndGeneration(t *testing.T) {
	server := &Server{id: "root", password: Secret("master", "root")}
	handler := server.handler()

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/info", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated native request status = %d", unauthorized.Code)
	}

	withoutGeneration := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	withoutGeneration.SetBasicAuth(Username, server.password)
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, withoutGeneration)
	if missing.Code != http.StatusServiceUnavailable {
		t.Fatalf("request without adopted generation status = %d", missing.Code)
	}
}
func TestNativeProxyRejectsStaleGenerationAndStreamsAuthenticatedEvents(t *testing.T) {
	secret := Secret("master", "root")
	nativeRequests := 0
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeRequests++
		if r.Header.Get(TrustedHostHeader) != "" || r.Host == "" {
			http.Error(w, "internal host header leaked or native host missing", http.StatusBadRequest)
			return
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "opencode" || password != secret {
			http.Error(w, "native authorization missing", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Cookie") != "" {
			http.Error(w, "browser cookie leaked", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: heartbeat\ndata: ready\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer native.Close()
	target, err := url.Parse(native.URL)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		id:        "root",
		password:  secret,
		target:    target,
		transport: http.DefaultTransport.(*http.Transport).Clone(),
		process:   &nativeProcess{generation: "generation-2", ready: true},
	}
	worker := httptest.NewServer(server.handler())
	defer worker.Close()

	stale, err := http.NewRequest(http.MethodGet, worker.URL+"/api/event", nil)
	if err != nil {
		t.Fatal(err)
	}
	stale.SetBasicAuth(Username, secret)
	stale.Header.Set(GenerationHeader, "generation-1")
	staleResponse, err := http.DefaultClient.Do(stale)
	if err != nil {
		t.Fatal(err)
	}
	_ = staleResponse.Body.Close()
	if staleResponse.StatusCode != http.StatusServiceUnavailable || nativeRequests != 0 {
		t.Fatalf("stale generation status=%d native requests=%d", staleResponse.StatusCode, nativeRequests)
	}

	current, err := http.NewRequest(http.MethodGet, worker.URL+"/api/event", nil)
	if err != nil {
		t.Fatal(err)
	}
	current.SetBasicAuth(Username, secret)
	current.Header.Set(GenerationHeader, "generation-2")
	current.Header.Set("Cookie", "browser=session")
	current.Header.Set(TrustedHostHeader, "attacker.example")
	response, err := http.DefaultClient.Do(current)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "event: heartbeat\ndata: ready\n\n" || nativeRequests != 1 {
		t.Fatalf("event proxy response status=%d body=%q native requests=%d", response.StatusCode, body, nativeRequests)
	}
}

func TestNativeProxyPreservesProtocolUpgrade(t *testing.T) {
	secret := Secret("master", "root")
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "test-stream" {
			http.Error(w, "upgrade header missing", http.StatusBadRequest)
			return
		}
		if r.Host != "pilot.example" || r.Header.Get("Origin") != "https://pilot.example" || r.Header.Get(TrustedHostHeader) != "" {
			http.Error(w, "trusted terminal host or Origin missing", http.StatusBadRequest)
			return
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "opencode" || password != secret {
			http.Error(w, "native authorization missing", http.StatusUnauthorized)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-stream\r\n\r\n")
		_, _ = conn.Write([]byte("native-frame"))
		_ = conn.Close()
	}))
	defer native.Close()
	target, err := url.Parse(native.URL)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{id: "root", password: secret, target: target, transport: http.DefaultTransport.(*http.Transport).Clone(), process: &nativeProcess{generation: "generation-2", ready: true}}
	worker := httptest.NewServer(server.handler())
	defer worker.Close()

	req, err := http.NewRequest(http.MethodGet, worker.URL+"/api/pty/pty_resource/connect?ticket=one", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(Username, secret)
	req.Header.Set(GenerationHeader, "generation-2")
	req.Header.Set(TrustedHostHeader, "pilot.example")
	req.Header.Set("Origin", "https://pilot.example")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "test-stream")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols || string(body) != "native-frame" {
		t.Fatalf("upgrade response status=%d body=%q", response.StatusCode, body)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func gitEnv(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Worker", "GIT_AUTHOR_EMAIL=worker@example.invalid", "GIT_COMMITTER_NAME=Worker", "GIT_COMMITTER_EMAIL=worker@example.invalid")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}
