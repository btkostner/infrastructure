package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"net/url"
	"testing"
	"time"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/worker"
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

