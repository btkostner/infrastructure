package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/platform"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/worker"
	"github.com/jackc/pgx/v5"
)

type Config struct{ FrontURL, ProjectCatalogURL, FrontPassword, WorkerMaster, Projects, PilotURL string }
type Handler struct {
	store         *session.Store
	bridge        *platform.Bridge
	cfg           Config
	client        *http.Client
	sources       map[string]string
	notifications *notificationGateway
	Nudge         func(string)
}

func New(store *session.Store, b *platform.Bridge, c Config) *Handler {
	var sources map[string]string
	_ = json.Unmarshal([]byte(c.Projects), &sources)
	return &Handler{store: store, bridge: b, cfg: c, sources: sources,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

const pollInterval = 250 * time.Millisecond

var resourceID = regexp.MustCompile(`^/api/(?:experimental/)?(blob|pty|persistent-pty|shell)/([^/]+)`)
var sessionPath = regexp.MustCompile(`^/api/(?:experimental/)?session/([^/]+)`)
var sessionTerminalPath = regexp.MustCompile(`^/api/experimental/session/[^/]+/terminal$`)
var ptyConnectPath = regexp.MustCompile(`^/api/(?:pty|experimental/persistent-pty)/[A-Za-z0-9_-]+/connect$`)
var ptyConnectTokenPath = regexp.MustCompile(`^/api/(?:pty|experimental/persistent-pty)/[A-Za-z0-9_-]+/connect-token$`)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path == "/readyz" {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if _, _, err := h.store.Stats(ctx); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if isWorkerControlPath(r.URL.EscapedPath()) {
		http.NotFound(w, r)
		return
	}
	if !validRoutePath(r.URL) {
		http.Error(w, "invalid route path", http.StatusBadRequest)
		return
	}
	if isPairingRedemption(r) {
		h.front(w, r, "", true)
		return
	}
	ticketOnly := !h.authorized(r)
	if ticketOnly && !isPTYTicketUpgrade(r) {
		unauthorized(w, r)
		return
	}
	if isPTYTerminalRequest(r) && !isAllowedPTYOrigin(r, h.cfg.PilotURL) {
		http.Error(w, "invalid PTY origin", http.StatusForbidden)
		return
	}
	if isPTYConnectTokenRequest(r) && r.Header.Get("X-OpenCode-Ticket") != "1" {
		http.Error(w, "invalid PTY connect token request", http.StatusForbidden)
		return
	}
	if !ticketOnly && h.isNotificationPairing(r) {
		h.handleNotificationPairing(w, r)
		return
	}

	h.route(w, r, ticketOnly)
}

func (h *Handler) route(w http.ResponseWriter, r *http.Request, ticketOnly bool) {
	if r.URL.Path == "/api/session/active" && r.Method == http.MethodGet {
		h.listActive(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, startupPathPrefix) {
		h.startupEvents(w, r, strings.TrimPrefix(r.URL.Path, startupPathPrefix))
		return
	}
	if r.URL.Path == "/api/event" {
		if r.Method == http.MethodGet {
			h.events(w, r)
		} else {
			http.Error(w, "event stream is read-only", http.StatusMethodNotAllowed)
		}
		return
	}
	if r.URL.Path == "/api/worktree" {
		if r.Method == http.MethodPost {
			h.createWorktree(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "unsupported worktree operation", http.StatusNotImplemented)
			return
		}
	}
	if r.URL.Path == "/api/session" && r.Method == http.MethodGet {
		directory, err := directoryOf(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.front(w, r, directory, false)
		return
	}
	if r.URL.Path == "/api/session" && r.Method != http.MethodPost {
		http.Error(w, "unsupported session collection operation", http.StatusNotImplemented)
		return
	}
	if r.URL.Path == "/api/session" && r.Method == http.MethodPost {
		directory, err := directoryOf(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.createSession(w, r, directory)
		return
	}
	if !ticketOnly && isInfoRequest(r) {
		h.front(w, r, "", false)
		return
	}
	directory, err := directoryOf(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m := sessionPath.FindStringSubmatch(r.URL.Path)
	var owner session.Root
	var resourceGeneration string
	var sessionState string
	sessionDelete := len(m) > 1 && r.Method == http.MethodDelete && r.URL.Path == "/api/session/"+m[1]
	var deletePending bool
	if len(m) > 1 {
		owner, sessionState, deletePending, err = h.store.SessionRoute(r.Context(), m[1])
		switch {
		case err == nil && sessionDelete:
			h.deleteSession(w, r, owner, m[1], directory, sessionState, deletePending)
			return
		case err == nil && (deletePending || sessionState == "deleted" || sessionState == "retired" || owner.State == "expiring" || owner.State == "expired"):
			http.Error(w, "session is deleted", http.StatusGone)
			return
		case err == nil:
		case errors.Is(err, pgx.ErrNoRows) && !ticketOnly:
			primary, primaryErr := h.primarySession(r.Context(), http.MethodGet, m[1], nil)
			if primaryErr != nil {
				http.Error(w, "native primary session lookup failed", http.StatusBadGateway)
				return
			}
			if primary == nil {
				http.NotFound(w, r)
				return
			}
			if directory != "" && path.Clean(primary.Location.Directory) != directory {
				http.Error(w, "session and directory conflict", http.StatusConflict)
				return
			}
			h.front(w, r, "", false)
			return
		case err != nil:
			http.Error(w, "session ownership unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if directory != "" {
		byDirectory, e := h.store.ResolveDirectory(r.Context(), directory)
		if e != nil { // The configured seed is a front-only, read-only location.
			if !ticketOnly && directory == h.seedDirectory() && owner.ID == "" && isReadOnlyMethod(r.Method) {
				h.front(w, r, directory, false)
				return
			}
			http.Error(w, "unknown directory", http.StatusNotFound)
			return
		}
		if owner.ID != "" && owner.ID != byDirectory.ID {
			http.Error(w, "session and directory conflict", http.StatusConflict)
			return
		}
		owner = byDirectory
	}
	if len(m) > 1 && r.Method == http.MethodGet && r.URL.Path == "/api/session/"+m[1] && owner.State == "parked" {
		projection, err := h.store.SessionDetailProjection(r.Context(), owner.ID, m[1])
		if err != nil {
			http.Error(w, "session projection unavailable", http.StatusServiceUnavailable)
			return
		}
		if len(projection) == 0 {
			http.Error(w, "unknown session", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(projection)
		return
	}
	if r.URL.Path == "/api/worktree" && r.Method == http.MethodGet && owner.ID == "" {
		h.worktrees(w, r)
		return
	}
	if id := resourceID.FindStringSubmatch(r.URL.Path); len(id) == 3 {
		resourceOwner, generation, e := h.store.ResolveResource(r.Context(), resourceKind(id[1]), id[2])
		if e != nil {
			http.Error(w, "unknown owned resource", http.StatusNotFound)
			return
		}
		if owner.ID != "" && owner.ID != resourceOwner.ID {
			http.Error(w, "resource and location conflict", http.StatusConflict)
			return
		}
		owner, resourceGeneration = resourceOwner, generation
	} else if owner.ID == "" {
		if resourcePath(r.URL.Path) || isWorkerOnlyRoute(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/api/experimental/blob") || strings.HasPrefix(r.URL.Path, "/api/session/") || strings.HasPrefix(r.URL.Path, "/api/experimental/session/") {
			http.Error(w, "route requires an explicit owned location or resource", http.StatusBadRequest)
			return
		}
		h.front(w, r, "", false)
		return
	}
	if isPTYConnectTokenRequest(r) {
		ip, generation, err := h.waitReadyWorker(r.Context(), owner.ID)
		if err != nil {
			http.Error(w, "owned worker was not durably adopted before the request deadline", http.StatusServiceUnavailable)
			return
		}
		if resourceGeneration != "" && resourceGeneration != generation {
			http.Error(w, "resource generation fenced", http.StatusConflict)
			return
		}
		current, err := h.store.Root(r.Context(), owner.ID)
		if err != nil || current.Generation == "" || generation != current.Generation {
			http.Error(w, "worker generation is not durably adopted", http.StatusServiceUnavailable)
			return
		}
		h.proxy(w, trustedNativeRequest(r, h.cfg.PilotURL), ip, current.ID, current.Generation)
		return
	}
	var mutation *session.Operation
	if !isReadOnlyMethod(r.Method) {
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if e != nil {
			http.Error(w, "invalid mutation body", 400)
			return
		}
		var fields map[string]any
		_ = json.Unmarshal(body, &fields)
		nativeID, _ := fields["id"].(string)
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		kind, subject := "mutation", ""
		if len(m) > 1 {
			subject = m[1]
		}
		if strings.HasSuffix(r.URL.Path, "/prompt") {
			kind = "prompt"
			if nativeID == "" {
				http.Error(w, "prompt mutation requires a native message ID", 400)
				return
			}
			if key == "" {
				key = nativeID
			}
		}
		if strings.HasSuffix(r.URL.Path, "/fork") {
			kind = "fork"
		}
		notificationCallback := ""
		if kind == "prompt" && r.Method == http.MethodPost && r.URL.Path == "/api/session/"+subject+"/prompt" {
			body, notificationCallback, e = h.preparePromptNotification(body)
			if e != nil {
				http.Error(w, "invalid notification metadata", http.StatusBadRequest)
				return
			}
		}
		op, e := h.store.EnqueueMutation(r.Context(), owner.ID, session.Mutation{Key: key, Kind: kind, Subject: subject, NativeID: nativeID, Method: r.Method, Path: r.URL.RequestURI(), ContentType: r.Header.Get("Content-Type"), Body: body, NotificationCallback: notificationCallback})
		if e != nil {
			http.Error(w, e.Error(), http.StatusConflict)
			return
		}
		mutation = &op
	}
	if mutation != nil {
		if err := h.store.Wake(r.Context(), owner.ID); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		h.nudge(owner.ID)
	}
	current, err := h.store.Root(r.Context(), owner.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	var ip, generation string
	if shouldWakeWorker(r.Method) {
		ip, generation, err = h.waitReadyWorker(r.Context(), owner.ID)
		if err != nil {
			http.Error(w, "owned worker was not durably adopted before the request deadline", http.StatusServiceUnavailable)
			return
		}
		current, err = h.store.Root(r.Context(), owner.ID)
	} else {
		ip, _, _, generation, err = h.bridge.ResolveReadyWorker(r.Context(), current)
	}
	if err != nil {
		http.Error(w, "owned worker unavailable", http.StatusServiceUnavailable)
		return
	}
	if resourceGeneration != "" && resourceGeneration != generation {
		http.Error(w, "resource generation fenced", http.StatusConflict)
		return
	}
	if !generationMatches(current.Generation, generation) {
		http.Error(w, "worker generation fenced", http.StatusConflict)
		return
	}
	if current.Generation == "" || generation != current.Generation {
		http.Error(w, "worker generation is not durably adopted", http.StatusServiceUnavailable)
		return
	}
	if mutation != nil {
		op, e := h.waitOperation(r.Context(), mutation.ID)
		if e != nil {
			http.Error(w, "native mutation is pending", http.StatusServiceUnavailable)
			return
		}
		status := http.StatusNoContent
		if op.Status != nil {
			status = *op.Status
		}
		if op.ResultContentType != "" {
			w.Header().Set("Content-Type", op.ResultContentType)
		}
		w.WriteHeader(status)
		if len(op.Result) > 0 {
			_, _ = w.Write(op.Result)
		}
		return
	}
	if ticketOnly {
		h.proxy(w, trustedNativeRequest(r, h.cfg.PilotURL), ip, current.ID, current.Generation)
		return
	}
	h.proxy(w, withLocation(r, directory), ip, current.ID, current.Generation)
}

func (h *Handler) PrepareWorktree(ctx context.Context, root session.Root) error {
	if root.Phase == "prepared" {
		return nil
	}
	sourceFound := false
	for _, source := range h.sources {
		if source == root.Source {
			sourceFound = true
			break
		}
	}
	if !sourceFound || root.Source == "" {
		return errors.New("worktree source is not in the configured project catalog")
	}
	ip, _, _, generation, err := h.bridge.ResolveReadyWorker(ctx, root)
	if err != nil {
		return err
	}
	if root.Generation == "" || root.Generation != generation {
		return errors.New("worktree preparation generation is not durably adopted")
	}
	return h.prepareNativeWorktree(ctx, root, ip, generation)
}

func (h *Handler) prepareNativeWorktree(ctx context.Context, root session.Root, ip, generation string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	branch, err := h.store.WorktreeBranch(ctx, root.ID)
	if err != nil {
		return err
	}
	password := worker.Secret(h.cfg.WorkerMaster, root.ID)
	location, err := h.native(ctx, ip, http.MethodGet, "/api/location", nil, root.ID, generation, password)
	if err != nil {
		return err
	}
	defer location.Body.Close()
	if location.StatusCode != http.StatusOK {
		return errors.New("worker location is not ready")
	}
	var loc struct {
		Project map[string]any `json:"project"`
	}
	if err = json.NewDecoder(location.Body).Decode(&loc); err != nil {
		return err
	}
	projectID, _ := loc.Project["id"].(string)
	if projectID == "" {
		return errors.New("worker did not resolve project ID")
	}
	nativeRoot := "/data/worktrees/" + root.ID
	expectedDirectory := path.Join(nativeRoot, path.Base(root.ID))
	inventory, err := h.native(ctx, ip, http.MethodGet, "/api/worktree?projectID="+url.QueryEscape(projectID), nil, root.ID, generation, password)
	if err != nil {
		return err
	}
	if inventory.StatusCode != http.StatusOK {
		inventory.Body.Close()
		return errors.New("native worktree inventory is unavailable")
	}
	var existing []struct {
		Directory string `json:"directory"`
	}
	err = json.NewDecoder(inventory.Body).Decode(&existing)
	inventory.Body.Close()
	if err != nil {
		return err
	}
	for _, entry := range existing {
		if entry.Directory != expectedDirectory {
			continue
		}
		check, e := h.native(ctx, ip, http.MethodGet, "/api/location?location%5Bdirectory%5D="+url.QueryEscape(expectedDirectory), nil, root.ID, generation, password)
		if e != nil {
			return e
		}
		var actual struct {
			Directory string         `json:"directory"`
			Project   map[string]any `json:"project"`
		}
		decodeErr := json.NewDecoder(check.Body).Decode(&actual)
		check.Body.Close()
		if decodeErr != nil || check.StatusCode != http.StatusOK || actual.Directory != expectedDirectory || actual.Project["id"] != projectID {
			return errors.New("existing native worktree does not match its reserved root")
		}
		if err := h.store.BindWorktree(ctx, root.ID, expectedDirectory, nativeRoot); err != nil {
			return err
		}
		return h.store.SetSessionCreateDirectory(ctx, root.ID, expectedDirectory)
	}
	input := map[string]string{"projectID": projectID, "from": "/data/source", "directory": nativeRoot, "name": path.Base(root.ID)}
	if branch != "" {
		// The worker clones only the catalog source; select its branch, not a tag or revision expression.
		input["branch"] = worktreeBranchRef(branch)
	}
	response, err := h.native(ctx, ip, http.MethodPost, "/api/worktree", input, root.ID, generation, password)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		err := errors.New("native worktree creation failed")
		if response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusNotFound {
			return errors.Join(err, h.store.FailWorktree(ctx, root.ID))
		}
		return err
	}
	var result struct {
		Directory string `json:"directory"`
	}
	if err = json.NewDecoder(response.Body).Decode(&result); err != nil || result.Directory != expectedDirectory {
		return errors.New("native worktree did not match its reserved directory")
	}
	if err = h.store.BindWorktree(ctx, root.ID, expectedDirectory, nativeRoot); err != nil {
		return err
	}
	return h.store.SetSessionCreateDirectory(ctx, root.ID, expectedDirectory)
}
func (h *Handler) createWorktree(w http.ResponseWriter, r *http.Request) {
	directory, err := directoryOf(r)
	if err != nil || directory != "" {
		http.Error(w, "worktree admission does not accept a directory selector", http.StatusBadRequest)
		return
	}
	var input struct {
		ProjectID string `json:"projectID"`
		From      string `json:"from"`
		Name      string `json:"name"`
		Branch    string `json:"branch"`
		Directory string `json:"directory"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "invalid worktree request", 400)
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		http.Error(w, "invalid worktree request", 400)
		return
	}
	if input.From == "" {
		input.From = h.seedDirectory()
	}
	if input.ProjectID == "" {
		http.Error(w, "projectID is required", 400)
		return
	}
	if input.Name != "" || input.Directory != "" {
		http.Error(w, "custom worktree name and directory are not supported", 400)
		return
	}
	if input.Branch != "" && !validWorktreeBranch(input.Branch) {
		http.Error(w, "invalid worktree base branch", 400)
		return
	}
	source, ok := h.sources[input.From]
	if !ok || source == "" {
		http.Error(w, "unknown project source", 404)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	admission := session.WorktreeAdmission{
		Source: source, Project: input.ProjectID, From: input.From, Branch: input.Branch, Key: key,
		AllowLegacyReplay: input.From == h.seedDirectory(),
	}
	root, err := h.store.AdmitWorktree(r.Context(), admission)
	if errors.Is(err, session.ErrMutationConflict) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "worktree admission unavailable", http.StatusServiceUnavailable)
		return
	}
	h.nudge(root.ID)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if root.Phase == "failed" {
			http.Error(w, "worktree preparation failed", http.StatusBadGateway)
			return
		}
		if root.State == "expiring" || root.State == "expired" {
			http.Error(w, "worktree reservation expired", http.StatusGone)
			return
		}
		if root.Phase == "prepared" && root.Directory != "" {
			writeJSON(w, http.StatusOK, map[string]string{"directory": root.Directory})
			return
		}
		select {
		case <-r.Context().Done():
			message := "worktree preparation continues; check the worktree list"
			if key != "" {
				message = "worktree preparation continues; retry with the same Idempotency-Key"
			}
			http.Error(w, message, http.StatusServiceUnavailable)
			return
		case <-ticker.C:
		}
		root, err = h.store.Root(r.Context(), root.ID)
		if err != nil {
			http.Error(w, "worktree status unavailable", http.StatusServiceUnavailable)
			return
		}
	}
}

func validWorktreeBranch(branch string) bool {
	if branch == "HEAD" || branch == "@" || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.ContainsAny(branch, "~^:?*[\\") {
		return false
	}
	for _, c := range branch {
		if c <= ' ' || c == 127 {
			return false
		}
	}
	for component := range strings.SplitSeq(branch, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}

func worktreeBranchRef(branch string) string {
	return "refs/remotes/origin/" + branch
}

func (h *Handler) waitReadyWorker(ctx context.Context, rootID string) (string, string, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		current, err := h.store.Root(ctx, rootID)
		if err != nil {
			return "", "", err
		}
		if current.State == "active" && current.Generation != "" {
			ip, _, _, generation, err := h.bridge.ResolveReadyWorker(ctx, current)
			if err == nil && generation == current.Generation {
				return ip, generation, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *Handler) ReconcileWork(ctx context.Context, root session.Root) error {
	if root.Phase != "prepared" || root.State != "active" {
		return nil
	}
	ip, _, _, generation, err := h.bridge.ResolveReadyWorker(ctx, root)
	if err != nil {
		return err
	}
	if root.Generation == "" || root.Generation != generation {
		return errors.New("worker generation is not durably adopted")
	}
	password := worker.Secret(h.cfg.WorkerMaster, root.ID)
	ops, err := h.store.PendingOperations(ctx, root.ID)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if err := ctx.Err(); err != nil {
			return err
		}
		if op.State == "uncertain" {
			continue
		}
		if op.State == "accepted" {
			if op.Kind == "prompt" {
				if err = h.reconcileAcceptedPrompt(ctx, root, ip, generation, password, op); err != nil {
					return err
				}
			}
			continue
		}
		claimed, err := h.store.ClaimOperation(ctx, op.ID, generation)
		if err != nil {
			continue
		}
		resp, err := h.nativeRequest(ctx, ip, claimed.Method, claimed.Path, claimed.Body, claimed.ContentType, root.ID, generation, password)
		if err != nil {
			_ = h.store.MarkUncertain(ctx, claimed)
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		contentType := resp.Header.Get("Content-Type")
		status := resp.StatusCode
		resp.Body.Close()
		if readErr != nil {
			_ = h.store.MarkUncertain(ctx, claimed)
			continue
		}
		if claimed.Kind == "create" && status >= 200 && status < 300 {
			var result struct {
				Data struct {
					ID       string `json:"id"`
					ParentID string `json:"parentID"`
					Location struct {
						Directory string `json:"directory"`
					} `json:"location"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &result) != nil || result.Data.ID != claimed.Subject || result.Data.Location.Directory == "" {
				_ = h.store.MarkUncertain(ctx, claimed)
				continue
			}
			if err = h.store.ObserveSessionCreate(ctx, claimed, result.Data.ParentID, result.Data.Location.Directory, status, body, contentType); err != nil {
				return err
			}
			continue
		}
		if claimed.Kind == "fork" && status >= 200 && status < 300 {
			var result struct {
				Data struct {
					ID       string `json:"id"`
					ParentID string `json:"parentID"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &result) != nil || result.Data.ID == "" || result.Data.ParentID != claimed.Subject {
				_ = h.store.MarkUncertain(ctx, claimed)
				continue
			}
			if err = h.store.BindFork(ctx, root.ID, result.Data.ID, result.Data.ParentID, body); err != nil {
				return err
			}
		}
		if claimed.Kind == "mutation" && status >= 200 && status < 300 {
			if err = h.rememberCreatedResource(ctx, root.ID, generation, claimed.Path, body); err != nil {
				return err
			}
			if claimed.Method == http.MethodPatch {
				if match := sessionPath.FindStringSubmatch(claimed.Path); len(match) > 1 {
					snapshot, e := h.native(ctx, ip, http.MethodGet, "/api/session/"+url.PathEscape(match[1]), nil, root.ID, generation, password)
					if e != nil {
						if retryErr := h.store.RetrySessionPatch(ctx, claimed); retryErr != nil {
							return errors.Join(e, retryErr)
						}
						continue
					}
					projection, readErr := io.ReadAll(snapshot.Body)
					snapshotStatus := snapshot.StatusCode
					snapshot.Body.Close()
					if readErr != nil || snapshotStatus != http.StatusOK {
						retryErr := h.store.RetrySessionPatch(ctx, claimed)
						if retryErr != nil {
							return errors.Join(readErr, retryErr)
						}
						continue
					}
					if err = h.store.RefreshSessionProjection(ctx, root.ID, match[1], projection); err != nil {
						return errors.Join(err, h.store.RetrySessionPatch(ctx, claimed))
					}
				}
			}
		}
		if claimed.Kind == "prompt" && status >= 200 && status < 300 {
			err = h.store.AcceptOperation(ctx, claimed, status, body, contentType)
		} else {
			err = h.store.ObserveOperation(ctx, claimed, status, body, contentType)
		}
		if err != nil {
			return err
		}
	}
	version, err := h.store.ActivityVersion(ctx, root.ID, generation)
	if err != nil {
		return err
	}
	activeResp, err := h.native(ctx, ip, http.MethodGet, "/api/session/active", nil, root.ID, generation, password)
	if err != nil {
		return err
	}
	defer activeResp.Body.Close()
	if activeResp.StatusCode != http.StatusOK {
		return errors.New("native session activity sample failed")
	}
	var active struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err = json.NewDecoder(activeResp.Body).Decode(&active); err != nil {
		return err
	}
	busy := len(active.Data) > 0
	sessions, err := h.store.ListSessions(ctx, root.ID)
	if err != nil {
		return err
	}
	for _, owned := range sessions {
		resp, e := h.native(ctx, ip, http.MethodGet, "/api/experimental/session/"+url.PathEscape(owned.ID)+"/terminal", nil, root.ID, generation, password)
		if e != nil {
			return e
		}
		sample, e := io.ReadAll(resp.Body)
		resp.Body.Close()
		if e != nil {
			return e
		}
		if resp.StatusCode != http.StatusOK {
			return errors.New("native persistent terminal sample failed")
		}
		if endpointHasActivity("/api/pty", sample) {
			busy = true
		}
	}
	locationQuery := "location%5Bdirectory%5D=" + url.QueryEscape(root.Directory)
	for _, endpoint := range []string{"/api/permission/request?" + locationQuery, "/api/shell?" + locationQuery, "/api/pty?" + locationQuery} {
		resp, e := h.native(ctx, ip, http.MethodGet, endpoint, nil, root.ID, generation, password)
		if e != nil {
			return e
		}
		sample, e := io.ReadAll(resp.Body)
		resp.Body.Close()
		if e != nil {
			return e
		}
		if resp.StatusCode != http.StatusOK {
			return errors.New("native activity resource sample failed")
		}
		if endpointHasActivity(endpoint, sample) {
			busy = true
		}
	}
	for _, op := range ops {
		if op.State == "queued" || op.State == "running" || op.State == "uncertain" {
			busy = true
			break
		}
	}
	return h.store.RecordActivity(ctx, root.ID, generation, version, busy)
}
func (h *Handler) rememberCreatedResource(ctx context.Context, rootID, generation, requestPath string, body []byte) error {
	kind := ""
	switch {
	case strings.HasPrefix(requestPath, "/api/experimental/blob"):
		kind = "blob"
	case sessionTerminalPath.MatchString(requestPath) || strings.HasPrefix(requestPath, "/api/experimental/persistent-pty/"):
		kind = "persistent-pty"
	case strings.HasPrefix(requestPath, "/api/pty"):
		kind = "pty"
	case strings.HasPrefix(requestPath, "/api/shell"):
		kind = "shell"
	}
	if kind == "" {
		return nil
	}
	var result struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &result) != nil || result.Data.ID == "" {
		return nil
	}
	if kind == "blob" {
		generation = ""
	}
	return h.store.RememberResource(ctx, kind, result.Data.ID, rootID, generation)
}
func endpointHasActivity(endpoint string, body []byte) bool {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Data) == 0 {
		return false
	}
	if strings.HasPrefix(endpoint, "/api/permission/request") {
		var requests []json.RawMessage
		return json.Unmarshal(envelope.Data, &requests) == nil && len(requests) > 0
	}
	var items []struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(envelope.Data, &items) != nil {
		return false
	}
	for _, item := range items {
		if item.Status == "running" {
			return true
		}
	}
	return false
}

func (h *Handler) createSession(w http.ResponseWriter, r *http.Request, directory string) {
	var payload map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil || payload == nil {
		http.Error(w, "invalid session payload", 400)
		return
	}
	location, _ := payload["location"].(map[string]any)
	if d, ok := location["directory"].(string); ok {
		if directory != "" && path.Clean(directory) != path.Clean(d) {
			http.Error(w, "conflicting directory selectors", 400)
			return
		}
		directory = path.Clean(d)
	}
	parentID, _ := payload["parentID"].(string)
	var root session.Root
	var err error
	if parentID != "" {
		root, err = h.store.ResolveSession(r.Context(), parentID)
		if err != nil {
			http.Error(w, "unknown parent session", 404)
			return
		}
	} else {
		if directory == "" {
			directory = h.seedDirectory()
		}
		if directory == "" {
			http.Error(w, "session creation requires a configured catalog directory", 400)
			return
		}
		root, err = h.store.ResolveDirectory(r.Context(), directory)
		if err != nil {
			source, configured := h.sources[directory]
			if !configured {
				http.Error(w, "unknown directory", http.StatusNotFound)
				return
			}
			sessionID, idErr := sessionIDFromPayload(payload)
			if idErr != nil {
				http.Error(w, idErr.Error(), http.StatusBadRequest)
				return
			}
			if conflictErr := h.checkPrimarySessionID(r.Context(), sessionID); conflictErr != nil {
				writeSessionCreateError(w, conflictErr)
				return
			}
			payload["id"] = sessionID
			payload["location"] = map[string]any{"directory": directory}
			raw, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				http.Error(w, "invalid session payload", http.StatusBadRequest)
				return
			}
			if admitErr := h.store.AdmitSessionCreate(r.Context(), source, directory, sessionID, raw); admitErr != nil {
				switch {
				case errors.Is(admitErr, session.ErrSessionCreateGone):
					http.Error(w, admitErr.Error(), http.StatusGone)
				case errors.Is(admitErr, session.ErrMutationConflict):
					http.Error(w, admitErr.Error(), http.StatusConflict)
				default:
					http.Error(w, "session admission unavailable", http.StatusServiceUnavailable)
				}
				return
			}
			root, err = h.store.ResolveSession(r.Context(), sessionID)
			if err != nil {
				http.Error(w, "session admission unavailable", http.StatusServiceUnavailable)
				return
			}
			h.nudge(root.ID)
			h.finishDirectSessionCreate(w, r, root, sessionID)
			return
		}
	}
	if err != nil {
		http.Error(w, "unknown root location", 404)
		return
	}
	if parentID != "" {
		if directory != "" && path.Clean(directory) != path.Clean(root.Directory) {
			http.Error(w, "session and directory conflict", http.StatusConflict)
			return
		}
		p, e := h.store.ResolveSession(r.Context(), parentID)
		if e != nil || p.ID != root.ID {
			http.Error(w, "parent belongs to another root", 409)
			return
		}
	}
	sessionID, err := sessionIDFromPayload(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if conflictErr := h.checkPrimarySessionID(r.Context(), sessionID); conflictErr != nil {
		writeSessionCreateError(w, conflictErr)
		return
	}
	payload["id"] = sessionID
	payload["location"] = map[string]any{"directory": root.Directory}
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "invalid session payload", 400)
		return
	}
	opID, reservation, err := h.store.ReserveSessionCreate(r.Context(), root.ID, sessionID, parentID, raw)
	if errors.Is(err, session.ErrSessionCreateGone) {
		http.Error(w, err.Error(), http.StatusGone)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	h.nudge(root.ID)
	if reservation == "ready" {
		status, body, contentType, e := h.store.SessionCreateResult(r.Context(), sessionID)
		if e != nil {
			writeSessionCreateError(w, e)
			return
		}
		if status > 0 {
			if status >= 200 && status < 300 && !h.writeCatalogPublication(w, r.Context(), sessionID) {
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write(body)
			return
		}
		if !h.writeCatalogPublication(w, r.Context(), sessionID) {
			return
		}
		h.nativeSession(w, r, root, sessionID, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil)
		return
	}
	if _, err = h.waitOperation(r.Context(), opID); err != nil {
		http.Error(w, "session creation is pending worker readiness", http.StatusServiceUnavailable)
		return
	}
	status, body, contentType, err := h.store.SessionCreateResult(r.Context(), sessionID)
	if err != nil {
		writeSessionCreateError(w, err)
		return
	}
	if status == 0 {
		http.Error(w, "session creation result is unavailable", http.StatusServiceUnavailable)
		return
	}
	if status >= 200 && status < 300 && !h.writeCatalogPublication(w, r.Context(), sessionID) {
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func sessionIDFromPayload(payload map[string]any) (string, error) {
	value, present := payload["id"]
	id, ok := value.(string)
	if present && value != nil && !ok {
		return "", errors.New("session create ID must be a string or null")
	}
	if id == "" {
		generated, err := session.NewNativeSessionID()
		if err != nil {
			return "", err
		}
		id = generated
	}
	if !strings.HasPrefix(id, "ses") {
		return "", errors.New("session create ID must begin with ses")
	}
	return id, nil
}

func (h *Handler) finishDirectSessionCreate(w http.ResponseWriter, r *http.Request, root session.Root, sessionID string) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if root.State == "expiring" || root.State == "expired" {
			http.Error(w, "session reservation expired", http.StatusGone)
			return
		}
		if root.Phase == "failed" {
			http.Error(w, session.ErrSessionWorktreeFailed.Error(), http.StatusBadGateway)
			return
		}
		if root.Phase == "prepared" && root.Directory != "" {
			break
		}
		select {
		case <-r.Context().Done():
			http.Error(w, "session preparation continues; retry with the same session ID", http.StatusServiceUnavailable)
			return
		case <-ticker.C:
		}
		var err error
		root, err = h.store.RootForSession(r.Context(), sessionID)
		if err != nil {
			http.Error(w, "session status unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	opID := "create-" + sessionID
	if err := h.store.Wake(r.Context(), root.ID); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if _, err := h.waitOperation(r.Context(), opID); err != nil {
		http.Error(w, "session creation is pending worker readiness", http.StatusServiceUnavailable)
		return
	}
	status, body, contentType, err := h.store.SessionCreateResult(r.Context(), sessionID)
	if err != nil {
		writeSessionCreateError(w, err)
		return
	}
	if status >= 200 && status < 300 && !h.writeCatalogPublication(w, r.Context(), sessionID) {
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeSessionCreateError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	if errors.Is(err, session.ErrSessionCreateGone) {
		status = http.StatusGone
	}
	if errors.Is(err, session.ErrSessionWorktreeFailed) {
		status = http.StatusBadGateway
	}
	if errors.Is(err, errPrimarySessionConflict) || errors.Is(err, session.ErrMutationConflict) {
		status = http.StatusConflict
	}
	http.Error(w, err.Error(), status)
}

func (h *Handler) nativeSession(w http.ResponseWriter, r *http.Request, root session.Root, id, method, p string, payload any) {
	current, err := h.store.Root(r.Context(), root.ID)
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	ip, _, _, generation, err := h.bridge.ResolveReadyWorker(r.Context(), current)
	if err != nil {
		http.Error(w, "owned worker unavailable", 503)
		return
	}
	if current.Generation == "" || current.Generation != generation {
		http.Error(w, "worker generation is not durably adopted", http.StatusServiceUnavailable)
		return
	}
	resp, err := h.native(r.Context(), ip, method, p, payload, current.ID, generation, worker.Secret(h.cfg.WorkerMaster, current.ID))
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	copyResponse(w, resp)
}

func (h *Handler) deleteSession(w http.ResponseWriter, r *http.Request, owner session.Root, id, directory, state string, pending bool) {
	if directory != "" && owner.Directory != "" && path.Clean(owner.Directory) != directory {
		http.Error(w, "session and directory conflict", http.StatusConflict)
		return
	}
	ctx := r.Context()
	var op session.Operation
	var err error
	if pending || state == "deleted" || state == "retired" || owner.State == "expiring" || owner.State == "expired" {
		op, err = h.store.SessionDeleteOperation(ctx, owner.ID, id)
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "session is deleted", http.StatusGone)
			return
		}
	} else {
		op, err = h.store.RequestSessionDelete(ctx, owner.ID, id, r.URL.Path)
		if err != nil {
			http.Error(w, "session deletion could not be queued", http.StatusConflict)
			return
		}
	}
	if err != nil {
		http.Error(w, "session deletion receipt unavailable", http.StatusServiceUnavailable)
		return
	}
	if op.State != "done" {
		if err := h.store.Wake(ctx, owner.ID); err != nil {
			http.Error(w, "session deletion is pending", http.StatusServiceUnavailable)
			return
		}
		h.nudge(owner.ID)
		op, err = h.waitOperation(ctx, op.ID)
		if err != nil {
			http.Error(w, "session deletion is pending", http.StatusServiceUnavailable)
			return
		}
	}
	if op.Status == nil || (*op.Status < 200 || *op.Status >= 300) && *op.Status != http.StatusNotFound {
		http.Error(w, "native session deletion failed", http.StatusBadGateway)
		return
	}
	if owner.State != "expired" {
		h.nudge(owner.ID)
	}
	if err := h.store.PublishSessionTombstone(ctx, id, h.applyPrimaryCatalog); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "native primary session deletion is pending", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) waitOperation(ctx context.Context, id string) (session.Operation, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		op, err := h.store.GetOperation(ctx, id)
		if err != nil {
			return session.Operation{}, err
		}
		if op.State == "done" || op.State == "accepted" {
			return op, nil
		}
		if op.State == "uncertain" {
			return op, errors.New("operation result is uncertain")
		}
		select {
		case <-ctx.Done():
			return op, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *Handler) listSessions(w http.ResponseWriter, r *http.Request, rootID string) {
	rows, err := h.store.ListSessions(r.Context(), rootID)
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	data := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		if info := sessionInfo(row.Projection); len(info) != 0 {
			data = append(data, info)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "cursor": map[string]any{}})
}

func sessionInfo(projection json.RawMessage) json.RawMessage {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(projection, &envelope) == nil && len(envelope.Data) > 0 {
		return envelope.Data
	}
	return projection
}

func (h *Handler) listActive(w http.ResponseWriter, r *http.Request) {
	rows, err := h.store.ListSessions(r.Context(), "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	owned := make(map[string]bool, len(rows))
	for _, row := range rows {
		owned[row.ID] = true
	}
	roots, err := h.store.Roots(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	active := map[string]json.RawMessage{}
	for _, root := range roots {
		if root.Phase != "prepared" || root.State != "active" {
			continue
		}
		ip, _, _, generation, err := h.bridge.ResolveReadyWorker(r.Context(), root)
		if err != nil {
			http.Error(w, "owned worker unavailable", http.StatusServiceUnavailable)
			return
		}
		if root.Generation == "" || root.Generation != generation {
			http.Error(w, "worker generation is not durably adopted", http.StatusServiceUnavailable)
			return
		}
		resp, err := h.native(r.Context(), ip, http.MethodGet, "/api/session/active", nil, root.ID, generation, worker.Secret(h.cfg.WorkerMaster, root.ID))
		if err != nil {
			http.Error(w, "owned worker unavailable", http.StatusBadGateway)
			return
		}
		var data struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&data)
		status := resp.StatusCode
		resp.Body.Close()
		if decodeErr != nil || status != http.StatusOK {
			http.Error(w, "native activity sample failed", http.StatusBadGateway)
			return
		}
		for id, value := range data.Data {
			if owned[id] {
				active[id] = value
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": active})
}
func (h *Handler) worktrees(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.ListWorktreeDirectories(r.Context(), r.URL.Query().Get("projectID"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) front(w http.ResponseWriter, r *http.Request, directory string, pairing bool) {
	target := h.cfg.FrontURL + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		http.Error(w, err.Error(), 400)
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
	req.Header.Del("X-OpenCode-Directory")
	req.Header.Del(worker.TrustedHostHeader)
	if !pairing {
		req.Header.Del("Cookie")
	}
	if isInfoRequest(r) {
		req.Header.Del("Accept-Encoding")
	}
	if directory != "" {
		q := req.URL.Query()
		if r.Method == http.MethodGet && r.URL.Path == "/api/session" {
			q.Set("directory", directory)
			q.Del("location[directory]")
		} else {
			q.Set("location[directory]", directory)
			q.Del("directory")
		}
		req.URL.RawQuery = q.Encode()
	}
	resp, err := h.client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	if isInfoRequest(r) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := rewriteInfoResponse(w, resp, h.cfg.PilotURL); err != nil {
			http.Error(w, "invalid upstream info response", http.StatusBadGateway)
		}
		return
	}
	copyResponse(w, resp)
}
func rewriteInfoResponse(w http.ResponseWriter, resp *http.Response, origin string) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return errors.New("invalid info JSON object")
	}
	fields["urls"], _ = json.Marshal([]string{origin})
	body, err = json.Marshal(fields)
	if err != nil {
		return err
	}
	for key, values := range resp.Header {
		if strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Content-Encoding") {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(body)
	return err
}

func (h *Handler) proxy(w http.ResponseWriter, r *http.Request, ip, rootID, generation string) {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(ip, worker.Port)}
	h.proxyTo(w, r, target, rootID, generation)
}

func (h *Handler) proxyTo(w http.ResponseWriter, r *http.Request, target *url.URL, rootID, generation string) {
	if isWorkerControlPath(r.URL.EscapedPath()) {
		http.NotFound(w, r)
		return
	}
	observeTerminals := r.Method == http.MethodGet && sessionTerminalPath.MatchString(r.URL.Path)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			query := req.Out.URL.Query()
			query.Del("auth_token")
			req.Out.URL.RawQuery = query.Encode()
			req.Out.Header.Del("Cookie")
			req.Out.Header.Del("X-OpenCode-Directory")
			req.Out.Header.Del("X-Forwarded-Authorization")
			req.Out.Header.Del(worker.TrustedHostHeader)
			if observeTerminals {
				req.Out.Header.Del("Accept-Encoding")
			}
			if isPTYTerminalRequest(req.In) && isAllowedPTYOrigin(req.In, h.cfg.PilotURL) {
				if host, err := originHost(h.cfg.PilotURL); err == nil {
					req.Out.Header.Set(worker.TrustedHostHeader, host)
				}
			}
			req.Out.Header.Set("Authorization", basic(worker.Username, worker.Secret(h.cfg.WorkerMaster, rootID)))
			req.Out.Header.Set(worker.GenerationHeader, generation)
			req.Out.Header.Set("X-OpenCode-Root", rootID)
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "owned worker unavailable", http.StatusBadGateway)
		},
	}
	if observeTerminals {
		proxy.ModifyResponse = func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				return nil
			}
			const maxTerminalInventory = 4 << 20
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxTerminalInventory+1))
			resp.Body.Close()
			if err != nil {
				return err
			}
			if len(body) > maxTerminalInventory {
				return errors.New("terminal list exceeds the response size limit")
			}
			var list struct {
				Data []struct{ ID string `json:"id"` } `json:"data"`
			}
			if err := json.Unmarshal(body, &list); err != nil {
				return err
			}
			for _, terminal := range list.Data {
				if terminal.ID == "" {
					return errors.New("terminal list is missing a resource ID")
				}
				if err := h.store.RememberResource(r.Context(), "persistent-pty", terminal.ID, rootID, generation); err != nil {
					return err
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return nil
		}
	}
	proxy.ServeHTTP(w, r)
}
func (h *Handler) native(ctx context.Context, ip, method, p string, payload any, rootID, generation, password string) (*http.Response, error) {
	var body []byte
	if payload != nil {
		switch value := payload.(type) {
		case json.RawMessage:
			body = value
		case []byte:
			body = value
		default:
			var err error
			body, err = json.Marshal(value)
			if err != nil {
				return nil, err
			}
		}
	}
	return h.nativeRequest(ctx, ip, method, p, body, "application/json", rootID, generation, password)
}

func (h *Handler) nativeRequest(ctx context.Context, ip, method, p string, body []byte, contentType, rootID, generation, password string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+ip+":"+worker.Port+p, reader)
	if err != nil {
		return nil, err
	}
	if isWorkerControlPath(req.URL.EscapedPath()) {
		return nil, errors.New("gateway cannot forward a worker control request")
	}
	req.SetBasicAuth(worker.Username, password)
	req.Header.Set(worker.GenerationHeader, generation)
	req.Header.Set("X-OpenCode-Root", rootID)
	if contentType != "" {
		req.Header.Set("content-type", contentType)
	}
	return h.client.Do(req)

}
func (h *Handler) events(w http.ResponseWriter, r *http.Request) {
	host, err := originHost(h.cfg.PilotURL)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, h.cfg.FrontURL+r.URL.RequestURI(), nil)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	req.Host = host
	req.Header.Set("Authorization", basic("opencode", h.cfg.FrontPassword))
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", "https")
	front, err := h.client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer front.Body.Close()
	for key, values := range front.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(front.StatusCode)
	if front.StatusCode != http.StatusOK {
		_, _ = io.Copy(w, front.Body)
		return
	}
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var mu sync.Mutex
	write := func(data []byte) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write(data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	go func() { _, _ = io.Copy(eventWriter{write: write}, front.Body); cancel() }()
	seen := map[string]eventAttachment{}
	exited := make(chan eventStreamExit)
	for {
		roots, e := h.store.Roots(ctx)
		current := map[string]bool{}
		if e == nil {
			for _, root := range roots {
				if root.Phase != "prepared" || root.State != "active" {
					continue
				}
				current[root.ID] = true
				if !eventWorkerNeedsResolution(root, seen) {
					continue
				}
				ip, _, _, generation, e := h.bridge.ResolveReadyWorker(ctx, root)
				if e != nil || root.Generation == "" || root.Generation != generation {
					continue
				}
				if old, ok := seen[root.ID]; ok {
					old.cancel()
				}
				child, stop := context.WithCancel(ctx)
				seen[root.ID] = eventAttachment{generation: generation, cancel: stop}
				go func(root session.Root, ip, generation string, child context.Context) {
					h.workerEvents(child, r, root, ip, generation, write)
					select {
					case exited <- eventStreamExit{rootID: root.ID, generation: generation}:
					case <-child.Done():
					}
				}(root, ip, generation, child)
			}
		}
		for rootID, old := range seen {
			if !current[rootID] {
				old.cancel()
				delete(seen, rootID)
			}
		}
		select {
		case <-ctx.Done():
			for _, old := range seen {
				old.cancel()
			}
			return
		case exit := <-exited:
			detachEventWorker(seen, exit.rootID, exit.generation)
		case <-time.After(time.Second):
		}
	}
}

type eventWriter struct{ write func([]byte) }

func (w eventWriter) Write(data []byte) (int, error) { w.write(data); return len(data), nil }

type eventAttachment struct {
	generation string
	cancel     context.CancelFunc
}

type eventStreamExit struct {
	rootID     string
	generation string
}

func eventWorkerNeedsResolution(root session.Root, seen map[string]eventAttachment) bool {
	current, ok := seen[root.ID]
	return !ok || root.Generation == "" || current.generation != root.Generation
}

func detachEventWorker(seen map[string]eventAttachment, rootID, generation string) bool {
	current, ok := seen[rootID]
	if !ok || current.generation != generation {
		return false
	}
	current.cancel()
	delete(seen, rootID)
	return true
}

func (h *Handler) workerEvents(ctx context.Context, browser *http.Request, root session.Root, ip, generation string, write func([]byte)) {
	q := browser.URL.Query()
	q.Del("auth_token")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ip+":"+worker.Port+"/api/event?"+q.Encode(), nil)
	if err != nil {
		return
	}
	req.SetBasicAuth(worker.Username, worker.Secret(h.cfg.WorkerMaster, root.ID))
	req.Header.Set(worker.GenerationHeader, generation)
	resp, err := h.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	reader := bufio.NewReader(resp.Body)
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		frame.WriteString(line)
		if line == "\n" {
			if data := federateEvent(frame.String(), root.Directory); len(data) > 0 {
				write(data)
			}
			frame.Reset()
		}
		if err != nil {
			return
		}
	}
}

func federateEvent(frame, directory string) []byte {
	var dataLine string
	for _, line := range strings.Split(frame, "\n") {
		if strings.HasPrefix(line, "data:") {
			dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			break
		}
	}
	if dataLine == "" {
		return nil
	}
	var event map[string]any
	if json.Unmarshal([]byte(dataLine), &event) != nil {
		return nil
	}
	if event["type"] == "server.connected" {
		return nil
	}
	if _, ok := event["location"]; !ok && directory != "" {
		event["location"] = map[string]string{"directory": directory}
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return nil
	}
	return append(append([]byte("data: "), raw...), '\n', '\n')
}

func (h *Handler) authorized(r *http.Request) bool {
	if token := r.URL.Query().Get("auth_token"); token != "" {
		if raw, err := base64.StdEncoding.DecodeString(token); err == nil {
			if user, password, ok := strings.Cut(string(raw), ":"); ok && user == "opencode" && h.authorizedSecret(password) {
				return true
			}
		}
	}
	if user, supplied, ok := r.BasicAuth(); ok && user == "opencode" && h.authorizedSecret(supplied) {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin != "" {
		originURL, err := url.Parse(origin)
		if err != nil || originURL.Host != r.Host {
			return false
		}
	}
	cookieName := "opencode_session"
	if parsed, err := url.Parse("http://" + r.Host); err == nil && parsed.Port() != "" {
		cookieName += "_" + parsed.Port()
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	return h.validSession(cookie.Value)
}

func (h *Handler) authorizedSecret(secret string) bool {
	return hmac.Equal([]byte(secret), []byte(h.cfg.FrontPassword)) || h.validSession(secret)
}
func (h *Handler) validSession(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || expires <= time.Now().Unix() {
		return false
	}
	key := hmac.New(sha256.New, []byte(h.cfg.FrontPassword))
	_, _ = key.Write([]byte("opencode-session-v1"))
	mac := hmac.New(sha256.New, key.Sum(nil))
	_, _ = mac.Write([]byte(parts[0]))
	expected, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && hmac.Equal(mac.Sum(nil), expected)
}
func shouldWakeWorker(method string) bool { return !isReadOnlyMethod(method) }
func unauthorized(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Sec-Fetch-Mode") == "" || r.Header.Get("Sec-Fetch-Mode") == "navigate" {
		w.Header().Set("WWW-Authenticate", `Basic realm="Secure Area"`)
	}
	w.WriteHeader(401)
	_, _ = io.WriteString(w, `{"_tag":"UnauthorizedError","message":"Authentication required"}`)
}
func isPairingRedemption(r *http.Request) bool {
	return r.Method == http.MethodGet && regexp.MustCompile(`^/auth/connect/[^/]+$`).MatchString(r.URL.Path)
}
func validRoutePath(u *url.URL) bool {
	_, err := url.ParseQuery(u.RawQuery)
	return err == nil && !strings.Contains(u.Path, "\\")
}
func isInfoRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/api/info"
}
func isPTYTerminalRequest(r *http.Request) bool {
	return r != nil && (r.Method == http.MethodGet && ptyConnectPath.MatchString(r.URL.Path) || isPTYConnectTokenRequest(r))
}
func isPTYConnectTokenRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && ptyConnectTokenPath.MatchString(r.URL.Path)
}
func isAllowedPTYOrigin(r *http.Request, canonicalOrigin string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	originURL, err := url.Parse(origin)
	canonical, canonicalErr := url.Parse(canonicalOrigin)
	return err == nil && canonicalErr == nil && originURL.Scheme == "https" && originURL.Host == r.Host && r.Host == canonical.Host &&
		originURL.User == nil && originURL.Path == "" && originURL.RawQuery == "" && originURL.Fragment == ""
}
func trustedNativeRequest(r *http.Request, canonicalOrigin string) *http.Request {
	request := r.Clone(r.Context())
	request.Header = r.Header.Clone()
	request.Header.Del(worker.TrustedHostHeader)
	if request.Header.Get("Origin") != "" {
		request.Header.Set("Origin", canonicalOrigin)
	}
	return request
}

func isPTYTicketUpgrade(r *http.Request) bool {
	if r.Method != http.MethodGet || !ptyConnectPath.MatchString(r.URL.Path) || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	hasUpgrade := false
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				hasUpgrade = true
			}
		}
	}
	tickets, ok := r.URL.Query()["ticket"]
	keys := r.Header.Values("Sec-WebSocket-Key")
	decodedKey, keyErr := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	return hasUpgrade && ok && len(tickets) == 1 && tickets[0] != "" &&
		len(keys) == 1 && keyErr == nil && len(decodedKey) == 16 && r.Header.Get("Sec-WebSocket-Version") == "13"
}
func resourcePath(p string) bool {
	return strings.HasPrefix(p, "/api/experimental/fs/") || strings.HasPrefix(p, "/api/experimental/vcs/") || strings.HasPrefix(p, "/api/fs/") || strings.HasPrefix(p, "/api/vcs/")
}
func isWorkerOnlyRoute(p string) bool {
	return strings.HasPrefix(p, "/api/pty/") || strings.HasPrefix(p, "/api/experimental/persistent-pty/") || strings.HasPrefix(p, "/api/shell") || strings.HasPrefix(p, "/api/permission/request") || strings.HasPrefix(p, "/api/experimental/blob")
}
func resourceKind(s string) string {
	if s == "blob" {
		return "blob"
	}
	if s == "persistent-pty" {
		return "persistent-pty"
	}
	if s == "shell" {
		return "shell"
	}
	return "pty"
}
func isReadOnlyMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}
func (h *Handler) seedDirectory() string {
	if len(h.sources) != 1 {
		return ""
	}
	for directory := range h.sources {
		return directory
	}
	return ""
}
func withLocation(r *http.Request, directory string) *http.Request {
	if directory == "" {
		return r
	}
	clone := r.Clone(r.Context())
	clone.URL = new(url.URL)
	*clone.URL = *r.URL
	q := clone.URL.Query()
	q.Del("directory")
	q.Set("location[directory]", directory)
	clone.URL.RawQuery = q.Encode()
	return clone
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func copyResponse(w http.ResponseWriter, resp *http.Response) {
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(flushWriter{ResponseWriter: w}, resp.Body)
}

type flushWriter struct{ http.ResponseWriter }

func (w flushWriter) Write(p []byte) (int, error) {
	n, e := w.ResponseWriter.Write(p)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return n, e
}
func generationMatches(expected, actual string) bool { return expected == "" || expected == actual }
func directoryOf(r *http.Request) (string, error) {
	values := make([]string, 0, 3)
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", errors.New("malformed request query")
	}
	for _, key := range []string{"location[directory]", "directory"} {
		values = append(values, query[key]...)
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
func (h *Handler) nudge(rootID string) {
	if h.Nudge != nil && rootID != "" {
		h.Nudge(rootID)
	}
}

func isWorkerControlPath(escapedPath string) bool {
	decoded, err := url.PathUnescape(escapedPath)
	if err != nil {
		return false
	}
	segment, _, _ := strings.Cut(strings.TrimPrefix(path.Clean(decoded), "/"), "/")
	switch "/" + segment {
	case "/healthz", "/readyz", "/init", worker.BindingPath:
		return true
	}
	return false
}
