package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/platform"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
)

type Config struct{ FrontURL, FrontPassword, WorkerMaster, Projects, PilotURL string }
type Handler struct {
	store       *session.Store
	bridge      *platform.Bridge
	cfg         Config
	client      *http.Client
	roots       map[string]string
	directories map[string]string
}

func New(store *session.Store, b *platform.Bridge, c Config) *Handler {
	return &Handler{store: store, bridge: b, cfg: c, client: &http.Client{Timeout: 0}, roots: map[string]string{}, directories: map[string]string{}}
}

var sessionPath = regexp.MustCompile(`^/api/(?:experimental/)?session/(ses[^/]+)(?:/|$)`)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(204)
		return
	}
	if r.URL.Path == "/readyz" {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if _, _, e := h.store.Stats(ctx); e != nil {
			http.Error(w, e.Error(), 503)
			return
		}
		w.WriteHeader(204)
		return
	}
	if !authenticated(r, h.cfg.FrontPassword) {
		w.Header().Set("WWW-Authenticate", `Basic realm="OpenCode"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/api/worktree" && r.Method == "POST" {
		h.createWorktree(w, r)
		return
	}
	h.route(w, r)
}
func (h *Handler) createWorktree(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ProjectID string `json:"projectID"`
		From      string `json:"from"`
		Name      string `json:"name"`
	}
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&input); e != nil {
		http.Error(w, "invalid worktree request", 400)
		return
	}
	var sources map[string]string
	if e := json.Unmarshal([]byte(h.cfg.Projects), &sources); e != nil {
		http.Error(w, "invalid project catalog", 500)
		return
	}
	source, ok := sources[input.From]
	if !ok || source == "" {
		http.Error(w, "unknown project source", 404)
		return
	}
	root, e := h.store.Admit(r.Context(), source, input.ProjectID)
	if e != nil {
		http.Error(w, e.Error(), 500)
		return
	}
	if e = h.bridge.EnsureScaleTarget(r.Context(), root); e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	if _, _, e = h.bridge.EnsureClaim(r.Context(), root); e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	ip, sandbox, uid, podUID, e := h.bridge.ResolveReadyWorker(r.Context(), root)
	if e != nil {
		http.Error(w, e.Error(), 503)
		return
	}
	if e = h.store.SetWorker(r.Context(), root.ID, uid, sandbox, podUID); e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	password := h.password(root.ID)
	body := map[string]string{"id": root.ID, "source": source, "projectID": input.ProjectID, "password": password}
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+ip+":4097/init", strings.NewReader(string(raw)))
	req.Header.Set("content-type", "application/json")
	req.SetBasicAuth("opencode-coordinator", password)
	resp, e := h.client.Do(req)
	if e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		http.Error(w, "worker initialization failed", 502)
		return
	}
	nativeRoot := "/data/worktrees/" + root.ID
	route, err := h.native(r.Context(), ip, "GET", "/api/location", nil, password)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	var location map[string]any
	_ = json.NewDecoder(route.Body).Decode(&location)
	_ = route.Body.Close()
	project, _ := location["project"].(map[string]any)
	if id, ok := project["id"].(string); ok {
		input.ProjectID = id
	}
	if input.ProjectID == "" {
		http.Error(w, "worker did not resolve project ID", 502)
		return
	}
	payload := map[string]any{"projectID": input.ProjectID, "from": "/data/source", "directory": nativeRoot, "name": path.Base(root.ID)}
	result, err := h.native(r.Context(), ip, "POST", "/api/worktree", payload, password)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer result.Body.Close()
	var worktree struct {
		Directory string `json:"directory"`
	}
	if e = json.NewDecoder(result.Body).Decode(&worktree); e != nil || worktree.Directory == "" {
		http.Error(w, "invalid native worktree response", 502)
		return
	}
	if e = h.store.BindWorktree(r.Context(), root.ID, worktree.Directory, nativeRoot); e != nil {
		http.Error(w, e.Error(), 409)
		return
	}
	if e = h.store.CompletePrepare(r.Context(), root.ID); e != nil {
		http.Error(w, e.Error(), 500)
		return
	}
	_ = uid
	h.directories[worktree.Directory] = root.ID
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"directory": worktree.Directory})
}
func (h *Handler) route(w http.ResponseWriter, r *http.Request) {
	directory, e := directoryOf(r)
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	m := sessionPath.FindStringSubmatch(r.URL.Path)
	var owner session.Root
	if len(m) > 1 {
		owner, e = h.store.ResolveSession(r.Context(), m[1])
		if e != nil {
			http.Error(w, "unknown session", 404)
			return
		}
	}
	if directory != "" {
		byDirectory, err := h.store.ResolveDirectory(r.Context(), directory)
		if err != nil {
			http.Error(w, "unknown directory", 404)
			return
		}
		if owner.ID != "" && owner.ID != byDirectory.ID {
			http.Error(w, "session and directory conflict", 409)
			return
		}
		owner = byDirectory
	}
	if r.URL.Path == "/api/session" && r.Method == "POST" {
		h.createSession(w, r, directory)
		return
	}
	if r.Method == http.MethodDelete && len(m) > 1 && r.URL.Path == "/api/session/"+m[1] && owner.ID != "" {
		if err := h.store.RetireSession(r.Context(), owner.ID, m[1]); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	if owner.ID == "" {
		if resourcePath(r.URL.Path) {
			http.Error(w, "filesystem and VCS requests require an explicit owned directory", http.StatusBadRequest)
			return
		}
		h.front(w, r)
		return
	}
	if err := h.store.Wake(r.Context(), owner.ID); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	current, err := h.store.Root(r.Context(), owner.ID)
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	if owner.State == "parked" || owner.State == "suspending" {
		if err = h.bridge.SetOperatingMode(r.Context(), current, "Running"); err != nil {
			http.Error(w, "worker wake pending", 503)
			return
		}
	}
	ip, sandbox, _, podUID, err := h.bridge.ResolveReadyWorker(r.Context(), current)
	if err != nil {
		http.Error(w, "owned worker unavailable", 503)
		return
	}
	if current.SandboxUID != "" && sandbox != current.SandboxUID {
		http.Error(w, "worker sandbox incarnation changed", 409)
		return
	}
	if !generationMatches(current.Generation, podUID) {
		http.Error(w, "worker generation fenced", 409)
		return
	}
	request := r
	if directory != "" {
		request = r.Clone(r.Context())
		request.URL = new(url.URL)
		*request.URL = *r.URL
		query := request.URL.Query()
		query.Del("directory")
		query.Set("location[directory]", directory)
		request.URL.RawQuery = query.Encode()
	}
	var operationID string
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		operationID, err = h.store.Enqueue(r.Context(), owner.ID, "prompt", r.URL.Path, []byte("{}"))
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
	}
	h.proxy(w, request, ip, h.password(owner.ID), operationID)
}
func (h *Handler) createSession(w http.ResponseWriter, r *http.Request, directory string) {
	var payload map[string]any
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); e != nil {
		http.Error(w, "invalid session payload", 400)
		return
	}
	location, _ := payload["location"].(map[string]any)
	if d, ok := location["directory"].(string); ok {
		if directory != "" && directory != d {
			http.Error(w, "conflicting directory selectors", 400)
			return
		}
		directory = d
	}
	var root session.Root
	var e error
	if directory != "" {
		root, e = h.store.ResolveDirectory(r.Context(), directory)
	} else if parent, ok := payload["parentID"].(string); ok && parent != "" {
		root, e = h.store.ResolveSession(r.Context(), parent)
	} else {
		http.Error(w, "session creation requires a prepared worktree", 400)
		return
	}
	if e != nil {
		http.Error(w, "unknown root location", 404)
		return
	}
	if parent, ok := payload["parentID"].(string); ok && parent != "" {
		p, err := h.store.ResolveSession(r.Context(), parent)
		if err != nil || p.ID != root.ID {
			http.Error(w, "parent belongs to another root", 409)
			return
		}
	}
	payload["location"] = map[string]any{"directory": root.Directory}
	raw, _ := json.Marshal(payload)
	sessionID, ok := payload["id"].(string)
	if !ok || sessionID == "" {
		http.Error(w, "session create requires a client-generated ID", 400)
		return
	}
	parentID, _ := payload["parentID"].(string)
	opID, reservation, e := h.store.ReserveSessionCreate(r.Context(), root.ID, sessionID, parentID, raw)
	if e != nil {
		http.Error(w, e.Error(), 409)
		return
	}
	if reservation == "ready" {
		ip, _, _, _, err := h.bridge.ResolveReadyWorker(r.Context(), root)
		if err != nil {
			http.Error(w, "owned worker unavailable", 503)
			return
		}
		resp, err := h.native(r.Context(), ip, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil, h.password(root.ID))
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		copyResponse(w, resp)
		return
	}
	ip, _, _, _, e := h.bridge.ResolveReadyWorker(r.Context(), root)
	if e != nil {
		http.Error(w, e.Error(), 503)
		return
	}
	resp, e := h.native(r.Context(), ip, r.Method, r.URL.RequestURI(), payload, h.password(root.ID))
	if e != nil {
		_ = h.store.CompleteDirect(context.Background(), opID, 0, true)
		http.Error(w, e.Error(), 502)
		return
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		_ = h.store.CompleteDirect(context.Background(), opID, resp.StatusCode, true)
		http.Error(w, readErr.Error(), 502)
		return
	}
	var result struct {
		Data struct {
			ID       string `json:"id"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
			ParentID string `json:"parentID"`
		} `json:"data"`
	}
	if e = json.Unmarshal(body, &result); e != nil || result.Data.ID != sessionID || result.Data.ParentID != parentID || result.Data.Location.Directory != root.Directory {
		_ = h.store.CompleteDirect(context.Background(), opID, resp.StatusCode, true)
		http.Error(w, "invalid native session binding", 502)
		return
	}
	if e = h.store.Bind(r.Context(), root.ID, result.Data.ID, result.Data.ParentID, root.Directory, body); e != nil {
		retired, stateErr := h.store.SessionRetired(context.Background(), root.ID, sessionID)
		if stateErr == nil && retired {
			cleanup, cleanupErr := h.native(context.Background(), ip, http.MethodDelete, "/api/session/"+url.PathEscape(sessionID), nil, h.password(root.ID))
			if cleanupErr == nil {
				cleanup.Body.Close()
				_ = h.store.CompleteCreate(context.Background(), root.ID, sessionID, http.StatusConflict)
			}
		}
		http.Error(w, e.Error(), 409)
		return
	}
	if e = h.store.CompleteCreate(r.Context(), root.ID, sessionID, resp.StatusCode); e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}
func (h *Handler) front(w http.ResponseWriter, r *http.Request) {
	req, e := http.NewRequestWithContext(r.Context(), r.Method, h.cfg.FrontURL+r.URL.RequestURI(), r.Body)
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	host, err := originHost(h.cfg.PilotURL)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	req.Header = r.Header.Clone()
	req.Host = host
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Authorization", basic("opencode", h.cfg.FrontPassword))
	resp, e := h.client.Do(req)
	if e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	defer resp.Body.Close()
	copyResponse(w, resp)
}
func (h *Handler) proxy(w http.ResponseWriter, r *http.Request, ip, password, operationID string) {
	target := *r.URL
	query := target.Query()
	query.Del("auth_token")
	target.RawQuery = query.Encode()
	u := "http://" + ip + ":4096" + target.RequestURI()
	req, e := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
	if e != nil {
		if operationID != "" {
			_ = h.store.CompleteDirect(context.Background(), operationID, 0, true)
		}
		http.Error(w, e.Error(), 400)
		return
	}
	req.Header = r.Header.Clone()
	req.Header.Del("Host")
	req.Header.Del("Cookie")
	req.Header.Del("X-OpenCode-Directory")
	req.Header.Del("X-Forwarded-Authorization")
	req.Header.Set("Authorization", basic("opencode", password))
	resp, e := h.client.Do(req)
	if e != nil {
		if operationID != "" {
			_ = h.store.CompleteDirect(context.Background(), operationID, 0, true)
		}
		http.Error(w, e.Error(), 502)
		return
	}
	defer resp.Body.Close()
	copyResponse(w, resp)
	if operationID != "" {
		_ = h.store.CompleteDirect(context.Background(), operationID, resp.StatusCode, false)
	}
}
func copyResponse(w http.ResponseWriter, r *http.Response) {
	for k, v := range r.Header {
		for _, x := range v {
			w.Header().Add(k, x)
		}
	}
	w.WriteHeader(r.StatusCode)
	_, _ = io.Copy(flushWriter{ResponseWriter: w}, r.Body)
}

type flushWriter struct {
	http.ResponseWriter
}

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, err
}
func generationMatches(expected, actual string) bool {
	return expected == "" || expected == actual
}

func (h *Handler) native(ctx context.Context, ip, method, p string, payload any, password string) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = strings.NewReader(string(raw))
	}
	req, e := http.NewRequestWithContext(ctx, method, "http://"+ip+":4096"+p, body)
	if e != nil {
		return nil, e
	}
	req.SetBasicAuth("opencode", password)
	if payload != nil {
		req.Header.Set("content-type", "application/json")
	}
	return h.client.Do(req)
}
func (h *Handler) password(root string) string {
	mac := hmac.New(sha256.New, []byte(h.cfg.WorkerMaster))
	_, _ = mac.Write([]byte(root))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func resourcePath(p string) bool {
	return strings.HasPrefix(p, "/api/experimental/fs/") || strings.HasPrefix(p, "/api/experimental/vcs/") || strings.HasPrefix(p, "/api/fs/") || strings.HasPrefix(p, "/api/vcs/")
}
func directoryOf(r *http.Request) (string, error) {
	var values []string
	for _, key := range []string{"location[directory]", "directory"} {
		values = append(values, r.URL.Query()[key]...)
	}
	for _, v := range r.Header.Values("X-OpenCode-Directory") {
		d, e := url.QueryUnescape(v)
		if e != nil {
			return "", errors.New("malformed directory selector")
		}
		values = append(values, d)
	}
	for _, v := range values {
		if !path.IsAbs(v) || strings.ContainsRune(v, 0) {
			return "", errors.New("directory selector must be an absolute path")
		}
	}
	if len(values) == 0 {
		return "", nil
	}
	first := path.Clean(values[0])
	for _, v := range values[1:] {
		if path.Clean(v) != first {
			return "", errors.New("conflicting directory selectors")
		}
	}
	return first, nil
}

func authenticated(r *http.Request, password string) bool {
	if user, supplied, ok := r.BasicAuth(); ok && user == "opencode" && hmac.Equal([]byte(supplied), []byte(password)) {
		return true
	}
	cookieName := "opencode_session"
	if parsed, err := url.Parse("http://" + r.Host); err == nil && parsed.Port() != "" {
		cookieName += "_" + parsed.Port()
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 2 {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || expires <= time.Now().Unix() {
		return false
	}
	key := hmac.New(sha256.New, []byte(password))
	_, _ = key.Write([]byte("opencode-session-v1"))
	signature := hmac.New(sha256.New, key.Sum(nil))
	_, _ = signature.Write([]byte(parts[0]))
	expected, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && hmac.Equal(signature.Sum(nil), expected)
}
