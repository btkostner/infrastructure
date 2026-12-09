// Package projectcatalog registers primary-local Git metadata for owned native worktrees.
package projectcatalog

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	Path     = "/ensure"
	Username = "catalog"

	worktreesRoot   = "/data/worktrees"
	maxRequestBytes = 8 << 10
)

// Config contains the shared password and exact, approved Git origin values.
type Config struct {
	Password string
	Sources  []string
}

// EnsureRequest identifies an owned worktree and its configured origin.
type EnsureRequest struct {
	RootID    string `json:"rootID"`
	Directory string `json:"directory"`
	Source    string `json:"source"`
}

// Directory returns the only native worktree path owned by rootID.
func Directory(rootID string) (string, bool) {
	// session.randomID encodes 16 bytes of randomness as lowercase hex.
	if len(rootID) != 32 {
		return "", false
	}
	for i := range len(rootID) {
		c := rootID[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", false
		}
	}
	return worktreesRoot + "/" + rootID + "/" + rootID, true
}

// New constructs the private catalog handler. The worktree mount must already exist.
func New(cfg Config) (http.Handler, error) {
	return newHandler(cfg, worktreesRoot)
}

type handler struct {
	base     string
	password [sha256.Size]byte
	configs  map[string]string
}

func newHandler(cfg Config, base string) (*handler, error) {
	if cfg.Password == "" {
		return nil, errors.New("project catalog password is required")
	}
	if len(cfg.Sources) == 0 {
		return nil, errors.New("project catalog requires approved Git origins")
	}
	h := &handler{base: base, password: sha256.Sum256([]byte(cfg.Password)), configs: make(map[string]string, len(cfg.Sources))}
	for _, source := range cfg.Sources {
		if source == "" || !utf8.ValidString(source) || strings.ContainsFunc(source, unicode.IsControl) {
			return nil, errors.New("project catalog has an invalid Git origin")
		}
		h.configs[source] = gitConfig(source)
	}
	return h, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.EscapedPath() != Path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	username, password, ok := r.BasicAuth()
	digest := sha256.Sum256([]byte(password))
	if !ok || username != Username || subtle.ConstantTimeCompare(digest[:], h.password[:]) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="project-catalog"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	ctx := r.Context()
	if ctx.Err() != nil {
		http.Error(w, "request canceled", http.StatusRequestTimeout)
		return
	}
	var request EnsureRequest
	if err := decodeRequest(w, r, &request); err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case ctx.Err() != nil:
			http.Error(w, "request canceled", http.StatusRequestTimeout)
		case errors.As(err, &tooLarge):
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		default:
			http.Error(w, "invalid request", http.StatusBadRequest)
		}
		return
	}
	if directory, ok := Directory(request.RootID); !ok || request.Directory != directory {
		http.Error(w, "directory is not owned by the root", http.StatusBadRequest)
		return
	}
	config, ok := h.configs[request.Source]
	if !ok {
		http.Error(w, "origin is not approved", http.StatusForbidden)
		return
	}
	if err := ensureRepository(ctx, h.base, request.RootID, config); err != nil {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			http.Error(w, "request canceled", http.StatusRequestTimeout)
		case errors.Is(err, errConflict):
			http.Error(w, "catalog path or Git metadata conflicts", http.StatusConflict)
		default:
			slog.ErrorContext(ctx, "ensuring project catalog metadata", "rootID", request.RootID, "error", err)
			http.Error(w, "could not ensure Git metadata", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeRequest(w http.ResponseWriter, r *http.Request, request *EnsureRequest) error {
	body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	defer body.Close()
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}
