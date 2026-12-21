package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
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
	if _, err := directoryOf(r); err == nil {
		t.Fatal("directory/header disagreement was admitted")
	}
}
func TestDirectorySelectorsNormalizeEquivalentPaths(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?location%5Bdirectory%5D=%2Fwork%2Fa%2F.", nil)
	r.Header.Set("X-OpenCode-Directory", "/work/a")
	if got, err := directoryOf(r); err != nil || got != "/work/a" {
		t.Fatalf("directoryOf() = %q, %v", got, err)
	}
}
func TestDirectorySelectorsRejectRelativePath(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?directory=relative", nil)
	if _, err := directoryOf(r); err == nil {
		t.Fatal("relative directory was admitted")
	}
}
func TestWorkerGenerationFenceRejectsReplacement(t *testing.T) {
	if !generationMatches("", "adopted") || !generationMatches("adopted", "adopted") || generationMatches("old", "new") {
		t.Fatal("worker generation fencing is incorrect")
	}
}
func TestPairingBypassesGlobalCredentialsOnlyOnExactGETRoute(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/auth/connect/code", true},
		{http.MethodPost, "/auth/connect/code", false},
		{http.MethodGet, "/auth/connect/code/extra", false},
		{http.MethodGet, "/auth/connect/", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := isPairingRedemption(r); got != tc.want {
			t.Errorf("%s %s pairing=%t, want %t", tc.method, tc.path, got, tc.want)
		}
	}
}
func TestBasicAndCookieAuthentication(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword: "secret", PilotURL: "https://pilot.example"}}
	r := httptest.NewRequest("GET", "https://pilot.example/api/info", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	if !h.authorized(r) {
		t.Fatal("valid native Basic credentials rejected")
	}
	expires := time.Now().Add(time.Hour).Unix()
	token := sessionToken("secret", strconv.FormatInt(expires, 10))
	r = httptest.NewRequest("GET", "https://pilot.example/api/info", nil)
	r.AddCookie(&http.Cookie{Name: "opencode_session", Value: token})
	if !h.authorized(r) {
		t.Fatal("valid native session cookie rejected")
	}
	r.Header.Set("Origin", "https://other.example")
	if h.authorized(r) {
		t.Fatal("cross-origin cookie request was accepted")
	}
}
func TestWorkerEventFederationDropsHandshakeAndAddsLocation(t *testing.T) {
	frame := []byte(federateEvent("data: {\"id\":\"e1\",\"type\":\"session.updated\",\"data\":{}}\n\n", "/work/tree"))
	if len(frame) == 0 {
		t.Fatal("worker event was not federated")
	}
	var got map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: "))), &got); err != nil {
		t.Fatal(err)
	}
	if got["location"].(map[string]any)["directory"] != "/work/tree" {
		t.Fatalf("federated location = %#v", got["location"])
	}
	if event := federateEvent("data: {\"id\":\"c\",\"type\":\"server.connected\",\"data\":{\"stream\":\"worker\"}}\n\n", "/work/tree"); event != nil {
		t.Fatal("worker handshake leaked to browser")
	}
}

func TestFrontPreservesPairingRedirectAndCookie(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "opencode_session", Value: "paired"})
		http.Redirect(w, r, "/", http.StatusFound)
	}))
	defer front.Close()
	h := &Handler{cfg: Config{FrontURL: front.URL, FrontPassword: "front", PilotURL: "https://pilot.example"}, client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	r := httptest.NewRequest(http.MethodGet, "https://pilot.example/auth/connect/code", nil)
	w := httptest.NewRecorder()
	h.front(w, r, "", true)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/" || len(w.Header().Values("Set-Cookie")) != 1 {
		t.Fatalf("pairing response lost redirect/cookie: status=%d headers=%v", w.Code, w.Header())
	}
}
func TestInfoUsesConfiguredOriginAndPreservesFields(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "pilot.example" || r.Header.Get("X-Forwarded-Host") != "pilot.example" || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("front received untrusted origin headers: host=%q headers=%v", r.Host, r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.4.5","urls":["http://127.0.0.1:4096","http://10.244.5.192:4096"],"other":{"kept":true}}`))
	}))
	defer front.Close()
	h := &Handler{cfg: Config{FrontURL: front.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"}, client: &http.Client{}}
	r := httptest.NewRequest(http.MethodGet, "https://attacker.example/api/info", nil)
	r.Host = "attacker.example"
	r.Header.Set("Authorization", basic("opencode", "secret"))
	r.Header.Set("X-Forwarded-Host", "attacker.example")
	r.Header.Set("X-Forwarded-Proto", "http")
	r.Header.Set("Origin", "https://attacker.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var got map[string]json.RawMessage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("info response status/body = %d %s", w.Code, w.Body)
	}
	var urls []string
	if json.Unmarshal(got["urls"], &urls) != nil || len(urls) != 1 || urls[0] != "https://pilot.example" {
		t.Fatalf("advertised URLs = %s", got["urls"])
	}
	if string(got["version"]) != `"2.4.5"` || string(got["other"]) != `{"kept":true}` {
		t.Fatalf("unrelated info fields changed: %s", w.Body)
	}
}

func TestInfoPassesThroughUpstreamErrors(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"offline"}`))
	}))
	defer front.Close()
	h := &Handler{cfg: Config{FrontURL: front.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"}, client: &http.Client{}}
	r := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || w.Body.String() != `{"error":"offline"}` {
		t.Fatalf("upstream error changed: status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestUnauthenticatedPTYTicketRequiresExactWebSocketConnect(t *testing.T) {
	for _, tc := range []struct {
		method, path, connection, upgrade string
		want                              bool
	}{
		{http.MethodGet, "/api/pty/pty_abc/connect?ticket=one", "Upgrade", "websocket", true},
		{http.MethodGet, "/api/experimental/persistent-pty/pty_abc/connect?ticket=one", "keep-alive, Upgrade", "websocket", true},
		{http.MethodGet, "/api/pty/pty_abc?ticket=one", "Upgrade", "websocket", false},
		{http.MethodGet, "/api/pty/pty_abc/connect-token?ticket=one", "Upgrade", "websocket", false},
		{http.MethodGet, "/api/pty/pty_abc/connect?ticket=", "Upgrade", "websocket", false},
		{http.MethodGet, "/api/pty/pty_abc/connect?ticket=one&ticket=two", "Upgrade", "websocket", false},
		{http.MethodGet, "/api/pty/pty_abc/connect?ticket=one", "keep-alive", "websocket", false},
		{http.MethodGet, "/api/pty/pty_abc/connect?ticket=one", "Upgrade", "h2c", false},
		{http.MethodPost, "/api/pty/pty_abc/connect?ticket=one", "Upgrade", "websocket", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Connection", tc.connection)
		r.Header.Set("Upgrade", tc.upgrade)
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		r.Header.Set("Sec-WebSocket-Version", "13")
		if got := isPTYTicketUpgrade(r); got != tc.want {
			t.Errorf("%s %s upgrade=%t, want %t", tc.method, tc.path, got, tc.want)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/pty/pty_abc/connect?ticket=one", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	if isPTYTicketUpgrade(r) {
		t.Fatal("WebSocket handshake without key was admitted")
	}
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	r.Header.Del("Sec-WebSocket-Version")
	if isPTYTicketUpgrade(r) {
		t.Fatal("unsupported WebSocket version was admitted")
	}
}
func TestPTYConnectTokenRequiresTrustedOriginAndExactRoute(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/api/pty/pty_abc/connect-token", true},
		{http.MethodPost, "/api/experimental/persistent-pty/pty_abc/connect-token", true},
		{http.MethodGet, "/api/pty/pty_abc/connect-token", false},
		{http.MethodPost, "/api/pty/pty_abc/connect-token/extra", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := isPTYConnectTokenRequest(r); got != tc.want {
			t.Errorf("%s %s token route=%t, want %t", tc.method, tc.path, got, tc.want)
		}
	}
	for _, tc := range []struct {
		host, origin string
		want         bool
	}{
		{"pilot.example", "https://pilot.example", true},
		{"pilot.example", "", true},
		{"attacker.example", "https://attacker.example", false},
		{"pilot.example", "https://pilot.example.attacker.invalid", false},
		{"pilot.example:443", "https://pilot.example", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/pty/pty_abc/connect-token", nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		if got := isAllowedPTYOrigin(r, "https://pilot.example"); got != tc.want {
			t.Errorf("host=%q origin=%q trusted=%t, want %t", tc.host, tc.origin, got, tc.want)
		}
	}
}
func TestPTYConnectTokenRejectsMissingBrowserProof(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword: "secret", PilotURL: "https://pilot.example"}}
	for _, tc := range []struct{ name, host, origin, ticketHeader string }{
		{"missing header", "pilot.example", "https://pilot.example", ""},
		{"hostile origin", "pilot.example", "https://attacker.example", "1"},
		{"hostile host", "attacker.example", "https://attacker.example", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/pty/pty_abc/connect-token", nil)
			r.Host = tc.host
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("X-OpenCode-Ticket", tc.ticketHeader)
			r.Header.Set("Authorization", basic("opencode", "secret"))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("request status = %d, want 403", w.Code)
			}
		})
	}
}

func TestInfoMalformedSuccessDoesNotLeakUpstreamBody(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"urls":["http://10.244.5.192:4096"]`))
	}))
	defer front.Close()
	h := &Handler{cfg: Config{FrontURL: front.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"}, client: &http.Client{}}
	r := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "10.244.5.192") {
		t.Fatalf("malformed upstream info was exposed: status=%d body=%q", w.Code, w.Body.String())
	}
}
func TestParkedSessionDetailUsesDurableProjectionWithoutWaking(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	const schema = "gateway_parked_session_test"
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
	root, err := store.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "ses_parked"
	const projection = `{"data":{"id":"ses_parked","title":"stored session"}}`
	if _, err = db.Exec(ctx, `INSERT INTO sessions(id,root_id,state,projection) VALUES ($1,$2,'ready',$3)`, sessionID, root.ID, projection); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `UPDATE roots SET state='parked' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	h := &Handler{store: store, cfg: Config{FrontPassword: "secret"}}
	r := httptest.NewRequest(http.MethodGet, "/api/session/"+sessionID, nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var got struct {
		Data struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Data.ID != sessionID || got.Data.Title != "stored session" {
		t.Fatalf("parked session response = %d %s", w.Code, w.Body)
	}
	current, err := store.Root(ctx, root.ID)
	if err != nil || current.State != "parked" {
		t.Fatalf("detail request woke parked root: state=%q err=%v", current.State, err)
	}
}

func TestWorkerProxyReplacesCredentialsAndRemovesCookie(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Query().Has("auth_token") {
			t.Error("browser auth token reached worker")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: Config{WorkerMaster: "master"}}
	r := httptest.NewRequest(http.MethodGet, "http://pilot.example/api/info?auth_token=browser", nil)
	r.Header.Set("Authorization", basic("opencode", "browser"))
	r.Header.Set("Cookie", "session=browser")
	r.Header.Set(worker.TrustedHostHeader, "attacker.example")
	w := httptest.NewRecorder()
	h.proxyTo(w, r, target, "root-id", "generation-1")
	if w.Code != http.StatusNoContent {
		t.Fatalf("proxy status=%d", w.Code)
	}
	if got.Get("Authorization") != basic(worker.Username, worker.Secret("master", "root-id")) {
		t.Fatalf("worker Authorization=%q", got.Get("Authorization"))
	}
	if got.Get("Cookie") != "" || got.Get(worker.GenerationHeader) != "generation-1" || got.Get(worker.TrustedHostHeader) != "" {
		t.Fatalf("unsafe worker headers: %v", got)
	}
}
func TestGatewayForwardsConfiguredPTYHostInsteadOfClientHeader(t *testing.T) {
	var gotHost, gotOrigin, gotTrusted string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotOrigin, gotTrusted = r.Host, r.Header.Get("Origin"), r.Header.Get(worker.TrustedHostHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: Config{WorkerMaster: "master", PilotURL: "https://pilot.example"}}
	r := httptest.NewRequest(http.MethodGet, "https://pilot.example/api/pty/pty_abc/connect?ticket=real", nil)
	r.Host = "pilot.example"
	r.Header.Set("Origin", "https://pilot.example")
	r.Header.Set(worker.TrustedHostHeader, "attacker.example")
	w := httptest.NewRecorder()
	h.proxyTo(w, trustedNativeRequest(r, h.cfg.PilotURL), target, "root-id", "generation-1")
	if w.Code != http.StatusNoContent || gotHost != target.Host || gotOrigin != "https://pilot.example" || gotTrusted != "pilot.example" {
		t.Fatalf("terminal proxy host/origin = %q/%q trusted=%q status=%d", gotHost, gotOrigin, gotTrusted, w.Code)
	}
}

func TestWorkerProxyRejectsControlRequestsBeforeForwarding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/bind" {
			t.Errorf("worker received control request %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: Config{FrontPassword: "front-secret"}}
	for _, tt := range []struct {
		method, path string
		upgrade      bool
	}{
		{method: http.MethodGet, path: "/healthz"},
		{method: http.MethodGet, path: "/readyz"},
		{method: http.MethodPost, path: "/init"},
		{method: http.MethodGet, path: "/bind"},
		{method: http.MethodPost, path: "/%62ind", upgrade: true},
		{method: http.MethodPost, path: "/api/../bind/?directory=/workspace/project"},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, nil)
			r.SetBasicAuth(worker.Username, h.cfg.FrontPassword)
			if tt.upgrade {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
			}
			w := httptest.NewRecorder()
			h.proxyTo(w, r, target, "root-id", "generation-1")
			if w.Code != http.StatusNotFound {
				t.Fatalf("worker proxy status=%d, want 404", w.Code)
			}
			if tt.path == "/healthz" || tt.path == "/readyz" {
				return // The gateway serves its own probes at these paths.
			}
			w = httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("gateway status=%d, want 404", w.Code)
			}
		})
	}
	r := httptest.NewRequest(http.MethodGet, "/api/bind", nil)
	w := httptest.NewRecorder()
	h.proxyTo(w, r, target, "root-id", "generation-1")
	if w.Code != http.StatusNoContent {
		t.Fatalf("application request status=%d, want 204", w.Code)
	}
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

func TestSessionCreateIDFollowsPinnedOptionalSchema(t *testing.T) {
	for _, payload := range []map[string]any{{}, {"id": nil}} {
		id, err := sessionIDFromPayload(payload)
		if err != nil || !strings.HasPrefix(id, "ses_") {
			t.Fatalf("optional session ID = %q, %v", id, err)
		}
	}
	if _, err := sessionIDFromPayload(map[string]any{"id": 4}); err == nil {
		t.Fatal("non-string session ID was accepted")
	}
}

func TestWorktreeInventoryUsesWorkerProjectWithoutWaking(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const schema = "gateway_worktree_inventory_test"
	if _, err = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	store := session.New(db)
	if err = store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}

	const source, seed = "https://example.invalid/source", "/workspace/project"
	const projectID, otherProjectID = "worker-project-id", "other-worker-project-id"
	prepare := func(root session.Root) string {
		t.Helper()
		nativeRoot := "/data/worktrees/" + root.ID
		dir := nativeRoot + "/" + root.ID
		if err := store.BindWorktree(ctx, root.ID, dir, nativeRoot); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	admit := func(key string) session.Root {
		t.Helper()
		root, err := store.AdmitWorktree(ctx, session.WorktreeAdmission{Source: source, Project: projectID, From: seed, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return root
	}
	projection := func(id, project, dir string) json.RawMessage {
		return json.RawMessage(`{"data":{"id":"` + id + `","projectID":"` + project + `","location":{"directory":"` + dir + `"}}}`)
	}
	setState := func(root session.Root, state string) {
		t.Helper()
		if _, err := db.Exec(ctx, `UPDATE roots SET state=$2 WHERE id=$1`, root.ID, state); err != nil {
			t.Fatal(err)
		}
	}

	const directID = "ses_direct_inventory"
	if err = store.AdmitSessionCreate(ctx, source, seed, directID, []byte(`{"id":"ses_direct_inventory"}`)); err != nil {
		t.Fatal(err)
	}
	direct, err := store.RootForSession(ctx, directID)
	if err != nil {
		t.Fatal(err)
	}
	directDir := prepare(direct)
	if err = store.Bind(ctx, direct.ID, directID, "", directDir, projection(directID, projectID, directDir)); err != nil {
		t.Fatal(err)
	}
	const forkID = "ses_inventory_fork"
	if err = store.BindFork(ctx, direct.ID, forkID, directID, projection(forkID, projectID, directDir)); err != nil {
		t.Fatal(err)
	}
	setState(direct, "parked")

	explicitDir := prepare(admit("explicit"))
	moved := admit("moved")
	movedDir := prepare(moved)
	const movedID = "ses_moved_inventory"
	movedPayload := []byte(`{"id":"ses_moved_inventory"}`)
	if _, _, err = store.ReserveSessionCreate(ctx, moved.ID, movedID, "", movedPayload); err != nil {
		t.Fatal(err)
	}
	if err = store.Bind(ctx, moved.ID, movedID, "", movedDir, projection(movedID, otherProjectID, movedDir)); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"expiring", "expired"} {
		root := admit(state)
		prepare(root)
		setState(root, state)
	}
	admit("unprepared")

	h := &Handler{store: store, cfg: Config{FrontPassword: "secret"}, Nudge: func(rootID string) {
		t.Fatalf("inventory nudged worker for root %q", rootID)
	}}
	check := func(project string, directories ...string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/worktree?projectID="+url.QueryEscape(project), nil)
		r.Header.Set("Authorization", basic("opencode", "secret"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var got []map[string]string
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" ||
			json.Unmarshal(w.Body.Bytes(), &got) != nil || got == nil || len(got) != len(directories) {
			t.Fatalf("inventory for %q = %d %s, want JSON array containing %v", project, w.Code, w.Body, directories)
		}
		want := make(map[string]bool, len(directories))
		for _, dir := range directories {
			want[dir] = true
		}
		for _, item := range got {
			if len(item) != 1 || !want[item["directory"]] {
				t.Fatalf("unexpected inventory entry for %q: %v", project, item)
			}
			delete(want, item["directory"])
		}
	}
	check(projectID, directDir, explicitDir)
	check(otherProjectID, movedDir)
	check(seed)
	check("unknown-project")

	if got := admit("moved"); got.ID != moved.ID {
		t.Fatalf("inventory changed explicit admission identity: replay root %q, want %q", got.ID, moved.ID)
	}
	got, err := store.Root(ctx, direct.ID)
	if err != nil || got.State != "parked" || got.Project != seed {
		t.Fatalf("inventory changed the parked root: %+v, %v", got, err)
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

func TestStockSessionCreateAdmitsCatalogAndReusesNativeID(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	const schema = "gateway_direct_session_test"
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
	t.Cleanup(func() { db.Close(); _, _ = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); admin.Close() })
	store := session.New(db)
	if err = store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	h := &Handler{store: store, cfg: Config{FrontPassword: "secret"},
		sources: map[string]string{"/workspace/project": "https://example.invalid/source"},
	}
	request := func(target, body string) int {
		t.Helper()
		requestCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body)).WithContext(requestCtx)
		r.Header.Set("Authorization", basic("opencode", "secret"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if status := request("/api/session?location%5Bdirectory%5D=%2Fworkspace%2Fhostile", `{"id":"ses_hostile"}`); status != http.StatusNotFound {
		t.Fatalf("unknown catalog selector status = %d", status)
	}
	roots, err := store.Roots(ctx)
	if err != nil || len(roots) != 0 {
		t.Fatalf("unknown directory created roots: %d, %v", len(roots), err)
	}

	body := `{"id":"ses_mobile","title":"Mobile session","location":{"directory":"/workspace/project"}}`
	if status := request("/api/session?location%5Bdirectory%5D=%2Fworkspace%2Fproject", body); status != http.StatusServiceUnavailable {
		t.Fatalf("stock mobile create status = %d", status)
	}
	if status := request("/api/session?location%5Bdirectory%5D=%2Fworkspace%2Fproject", body); status != http.StatusServiceUnavailable {
		t.Fatalf("same-ID retry status = %d", status)
	}
	roots, err = store.Roots(ctx)
	if err != nil || len(roots) != 1 || roots[0].Source != "https://example.invalid/source" {
		t.Fatalf("same-ID retries allocated roots=%+v, err=%v", roots, err)
	}
	var sessionCount int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id='ses_mobile'`).Scan(&sessionCount); err != nil || sessionCount != 1 {
		t.Fatalf("stock session reservations=%d, err=%v", sessionCount, err)
	}
	if status := request("/api/session", `{"title":"ID omitted by optional schema"}`); status != http.StatusServiceUnavailable {
		t.Fatalf("schema-valid missing-ID create status = %d", status)
	}
	if err = db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id LIKE 'ses_%'`).Scan(&sessionCount); err != nil || sessionCount != 2 {
		t.Fatalf("missing-ID schema admission created %d sessions, err=%v", sessionCount, err)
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
