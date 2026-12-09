package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/worker"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)
func TestDirectorySelectorsRejectDisagreement(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?location%5Bdirectory%5D=%2Fwork%2Fa", nil)
	r.Header.Set("X-OpenCode-Directory", "/work/b")
	if _, err := directoryOf(r); err == nil { t.Fatal("directory/header disagreement was admitted") }
}
func TestDirectorySelectorsNormalizeEquivalentPaths(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?location%5Bdirectory%5D=%2Fwork%2Fa%2F.", nil)
	r.Header.Set("X-OpenCode-Directory", "/work/a")
	if got, err := directoryOf(r); err != nil || got != "/work/a" { t.Fatalf("directoryOf() = %q, %v", got, err) }
}
func TestDirectorySelectorsRejectRelativePath(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?directory=relative", nil)
	if _, err := directoryOf(r); err == nil { t.Fatal("relative directory was admitted") }
}
func TestWorkerGenerationFenceRejectsReplacement(t *testing.T) {
	if !generationMatches("", "adopted") || !generationMatches("adopted", "adopted") || generationMatches("old", "new") { t.Fatal("worker generation fencing is incorrect") }
}
func TestPairingBypassesGlobalCredentialsOnlyOnExactGETRoute(t *testing.T) {
	for _, tc := range []struct{ method, path string; want bool }{
		{http.MethodGet, "/auth/connect/code", true},
		{http.MethodPost, "/auth/connect/code", false},
		{http.MethodGet, "/auth/connect/code/extra", false},
		{http.MethodGet, "/auth/connect/", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := isPairingRedemption(r); got != tc.want { t.Errorf("%s %s pairing=%t, want %t", tc.method, tc.path, got, tc.want) }
	}
}
func TestBasicAndCookieAuthentication(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword:"secret", PilotURL:"https://pilot.example"}}
	r := httptest.NewRequest("GET", "https://pilot.example/api/info", nil)
	r.Header.Set("Authorization", basic("opencode","secret"))
	if !h.authorized(r) { t.Fatal("valid native Basic credentials rejected") }
	expires := time.Now().Add(time.Hour).Unix()
	token := sessionToken("secret", strconv.FormatInt(expires, 10))
	r = httptest.NewRequest("GET", "https://pilot.example/api/info", nil)
	r.AddCookie(&http.Cookie{Name:"opencode_session", Value:token})
	if !h.authorized(r) { t.Fatal("valid native session cookie rejected") }
	r.Header.Set("Origin", "https://other.example")
	if h.authorized(r) { t.Fatal("cross-origin cookie request was accepted") }
}
func TestWorkerEventFederationDropsHandshakeAndAddsLocation(t *testing.T) {
	frame := []byte(federateEvent("data: {\"id\":\"e1\",\"type\":\"session.updated\",\"data\":{}}\n\n", "/work/tree"))
	if len(frame) == 0 { t.Fatal("worker event was not federated") }
	var got map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: "))), &got); err != nil { t.Fatal(err) }
	if got["location"].(map[string]any)["directory"] != "/work/tree" { t.Fatalf("federated location = %#v", got["location"]) }
	if event := federateEvent("data: {\"id\":\"c\",\"type\":\"server.connected\",\"data\":{\"stream\":\"worker\"}}\n\n", "/work/tree"); event != nil { t.Fatal("worker handshake leaked to browser") }
}

func TestFrontPreservesPairingRedirectAndCookie(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name:"opencode_session", Value:"paired"})
		http.Redirect(w, r, "/", http.StatusFound)
	}))
	defer front.Close()
	h := &Handler{cfg:Config{FrontURL:front.URL, FrontPassword:"front", PilotURL:"https://pilot.example"}, client:&http.Client{CheckRedirect:func(*http.Request, []*http.Request) error{return http.ErrUseLastResponse}}}
	r := httptest.NewRequest(http.MethodGet, "https://pilot.example/auth/connect/code", nil)
	w := httptest.NewRecorder()
	h.front(w, r, "", true)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/" || len(w.Header().Values("Set-Cookie")) != 1 {
		t.Fatalf("pairing response lost redirect/cookie: status=%d headers=%v", w.Code, w.Header())
	}
}

func TestWorkerProxyReplacesCredentialsAndRemovesCookie(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Query().Has("auth_token") { t.Error("browser auth token reached worker") }
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil { t.Fatal(err) }
	h := &Handler{cfg:Config{WorkerMaster:"master"}}
	r := httptest.NewRequest(http.MethodGet, "http://pilot.example/api/info?auth_token=browser", nil)
	r.Header.Set("Authorization", basic("opencode", "browser"))
	r.Header.Set("Cookie", "session=browser")
	w := httptest.NewRecorder()
	h.proxyTo(w, r, target, "root-id", "generation-1")
	if w.Code != http.StatusNoContent { t.Fatalf("proxy status=%d", w.Code) }
	if got.Get("Authorization") != basic(worker.Username, worker.Secret("master", "root-id")) { t.Fatalf("worker Authorization=%q", got.Get("Authorization")) }
	if got.Get("Cookie") != "" || got.Get(worker.GenerationHeader) != "generation-1" { t.Fatalf("unsafe worker headers: %v", got) }
}

func TestStockWorktreePayloadAndBranchValidation(t *testing.T) {
	var payload struct {
		ProjectID string `json:"projectID"`
		From      string `json:"from"`
		Branch    string `json:"branch"`
	}
	body := []byte(`{"projectID":"project-id","from":"/workspace/project","branch":"main"}`)
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ProjectID != "project-id" || payload.From != "/workspace/project" || !validWorktreeBranch(payload.Branch) {
		t.Fatalf("native browser worktree payload parsed as %+v", payload)
	}
	if got := worktreeBranchRef(payload.Branch); got != "refs/remotes/origin/main" {
		t.Fatalf("requested main branch mapped to %q", got)
	}
	for _, branch := range []string{"../other", "-c", "main~1", "main^{tree}", "refs/heads/main"} {
		if validWorktreeBranch(branch) {
			t.Errorf("branch ref %q was accepted as a branch name", branch)
		}
	}
}

func TestNativeWorktreeAdmissionWithoutIdempotencyHeader(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	const schema = "gateway_native_worktree_test"
	if _, err = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		admin.Close()
	})
	store := session.New(db)
	if err = store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		store:   store,
		sources: map[string]string{"/workspace/project": "https://example.invalid/source"},
	}
	body := `{"projectID":"project-id","from":"/workspace/project","branch":"main"}`
	admit := func(key, requestBody string) int {
		t.Helper()
		requestCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		r := httptest.NewRequest(http.MethodPost, "/api/worktree", strings.NewReader(requestBody)).WithContext(requestCtx)
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		h.createWorktree(w, r)
		return w.Code
	}
	if status := admit("", body); status != http.StatusServiceUnavailable {
		t.Fatalf("stock browser payload without Idempotency-Key status=%d", status)
	}
	if status := admit("", body); status != http.StatusServiceUnavailable {
		t.Fatalf("second distinct stock request status=%d", status)
	}
	keyedBody := `{"projectID":"project-id","from":"/workspace/project","branch":"main"}`
	if status := admit("stable-key", keyedBody); status != http.StatusServiceUnavailable {
		t.Fatalf("first explicit-key request status=%d", status)
	}
	if status := admit("stable-key", keyedBody); status != http.StatusServiceUnavailable {
		t.Fatalf("explicit-key replay status=%d", status)
	}
	if status := admit("stable-key", `{"projectID":"project-id","from":"/workspace/project","branch":"release"}`); status != http.StatusConflict {
		t.Fatalf("explicit-key branch conflict status=%d", status)
	}
	roots, err := store.Roots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 3 {
		t.Fatalf("admitted %d roots; want two independent stock reservations and one keyed reservation", len(roots))
	}
}
func TestPassiveNativeRequestsDoNotWakeParkedWorkers(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		if shouldWakeWorker(method) {
			t.Errorf("%s request would wake a parked worker", method)
		}
	}
	if !shouldWakeWorker(http.MethodPost) {
		t.Fatal("native mutation did not request worker activation")
	}
}

