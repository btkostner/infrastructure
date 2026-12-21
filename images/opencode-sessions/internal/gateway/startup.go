package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/jackc/pgx/v5"
)

const (
	startupPathPrefix        = "/api/gateway/session/"
	startupPollInterval      = time.Second
	startupHeartbeatInterval = 15 * time.Second
)

type startupStatus struct {
	SessionID string `json:"sessionID"`
	State     string `json:"state"`
	Phase     string `json:"phase,omitempty"`
	Message   string `json:"message,omitempty"`
}

func sessionStartupStatus(id string, record session.SessionStartup) startupStatus {
	switch {
	case record.RootState == "expiring" || record.RootState == "expired":
		return startupStatus{SessionID: id, State: "expired", Message: "Session reservation expired"}
	case record.DeletePending || record.SessionState == "deleted" || record.SessionState == "retired":
		return startupStatus{SessionID: id, State: "cancelled", Message: "Session was removed"}
	case record.SessionState == "ready":
		return startupStatus{SessionID: id, State: "ready"}
	case record.RootPhase == "failed":
		return startupStatus{SessionID: id, State: "failed", Phase: "preparing-worktree", Message: "Worktree preparation failed"}
	case record.SessionState == "failed" || record.OperationStatus >= 300:
		return startupStatus{SessionID: id, State: "failed", Phase: "creating-session", Message: "Session creation failed"}
	case record.OperationState == "uncertain":
		return startupStatus{SessionID: id, State: "uncertain", Phase: "creating-session", Message: "Session creation could not be confirmed"}
	case record.RootPhase == "prepared":
		return startupStatus{SessionID: id, State: "starting", Phase: "creating-session", Message: "Creating session"}
	case record.Generation != "":
		return startupStatus{SessionID: id, State: "starting", Phase: "preparing-worktree", Message: "Preparing worktree"}
	default:
		return startupStatus{SessionID: id, State: "starting", Phase: "waiting-for-worker", Message: "Starting container"}
	}
}

func (h *Handler) startupEvents(w http.ResponseWriter, r *http.Request, suffix string) {
	id, ok := strings.CutSuffix(suffix, "/startup")
	if !ok || !strings.HasPrefix(id, "ses") || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "startup stream is read-only", http.StatusMethodNotAllowed)
		return
	}
	// The ID is a correlation key, not authorization. The normal gateway
	// credentials and a durable session reservation are both required.
	load := func(ctx context.Context) (startupStatus, error) {
		ctx, cancel := context.WithTimeout(ctx, startupPollInterval)
		defer cancel()
		record, err := h.store.SessionStartup(ctx, id)
		if err != nil {
			return startupStatus{}, err
		}
		return sessionStartupStatus(id, record), nil
	}
	initial, err := load(r.Context())
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "session startup status unavailable", http.StatusServiceUnavailable)
		return
	}
	streamStartup(w, r.Context(), initial, load)
}

func streamStartup(w http.ResponseWriter, ctx context.Context, status startupStatus, load func(context.Context) (startupStatus, error)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	response := http.NewResponseController(w)
	encoder := json.NewEncoder(w)
	writeStatus := func() bool {
		if _, err := io.WriteString(w, "event: startup\ndata: "); err != nil {
			return false
		}
		if err := encoder.Encode(status); err != nil {
			return false
		}
		_, err := io.WriteString(w, "\n")
		return err == nil && response.Flush() == nil
	}
	if !writeStatus() || status.State != "starting" {
		return
	}
	poll := time.NewTicker(startupPollInterval)
	defer poll.Stop()
	heartbeat := time.NewTicker(startupHeartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil || response.Flush() != nil {
				return
			}
		case <-poll.C:
			next, err := load(ctx)
			if err != nil {
				return
			}
			if next != status {
				status = next
				if !writeStatus() || status.State != "starting" {
					return
				}
			}
		}
	}
}
