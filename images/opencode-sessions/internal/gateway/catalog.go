package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"path"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/jackc/pgx/v5"
)

const (
	catalogOwnerKey = "_opencodeSessionsPrimary"
	catalogTimeout  = 5 * time.Second
)

var errPrimarySessionConflict = errors.New("session ID is already in use on the native primary")

type catalogSession struct {
	ID          string          `json:"id"`
	ParentID    string          `json:"parentID"`
	Title       *string         `json:"title"`
	Agent       json.RawMessage `json:"agent"`
	Model       json.RawMessage `json:"model"`
	Permissions json.RawMessage `json:"permissions"`
	Location    struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Archived json.RawMessage `json:"archived"`
	} `json:"time"`
	Metadata map[string]json.RawMessage `json:"metadata"`
}

func (s *catalogSession) hasOwner(token string) bool {
	var marker string
	return s != nil && token != "" && json.Unmarshal(s.Metadata[catalogOwnerKey], &marker) == nil && marker == token
}

// RunPrimaryCatalog retries publication even when the owning worker is parked or gone.
func (h *Handler) RunPrimaryCatalog(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := h.store.PublishPendingCatalog(ctx, 16, h.applyPrimaryCatalog); err != nil && ctx.Err() == nil {
			log.Printf("primary session catalog: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *Handler) primaryRequest(ctx context.Context, method, endpoint string, payload any) (*http.Response, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, h.cfg.FrontURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if err := h.authenticateFront(req); err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return h.client.Do(req)
}

func (h *Handler) authenticateFront(req *http.Request) error {
	host, err := originHost(h.cfg.PilotURL)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Authorization", basic("opencode", h.cfg.FrontPassword))
	return nil
}

func (h *Handler) primarySession(ctx context.Context, method, id string, payload any) (*catalogSession, error) {
	endpoint := "/api/session"
	if method == http.MethodGet {
		endpoint += "/" + url.PathEscape(id)
	}
	resp, err := h.primaryRequest(ctx, method, endpoint, payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if method == http.MethodGet && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("primary session %s returned HTTP %d", method, resp.StatusCode)
	}
	var envelope struct {
		Data catalogSession `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, err
	}
	if envelope.Data.ID != id {
		return nil, errors.New("unexpected ID in primary session response")
	}
	return &envelope.Data, nil
}

func (h *Handler) checkPrimarySessionID(ctx context.Context, id string) error {
	_, state, deletePending, err := h.store.SessionRoute(ctx, id)
	if err == nil {
		if deletePending || state == "deleted" || state == "retired" {
			return session.ErrSessionCreateGone
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	existing, err := h.primarySession(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil // Registration remains the success gate; a failed probe cannot claim or overwrite an ID.
	}
	if existing != nil {
		return errPrimarySessionConflict
	}
	return nil
}

func (h *Handler) applyPrimaryCatalog(ctx context.Context, publication session.CatalogPublication) error {
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	id := publication.SessionID
	current, err := h.primarySession(ctx, http.MethodGet, id, nil)
	if err != nil {
		return err
	}
	if publication.Deleted {
		if current.hasOwner(publication.Token) {
			return h.deletePrimarySession(ctx, id)
		}
		return nil // Absent or a foreign row: this tombstone has nothing to remove.
	}
	if current != nil && !current.hasOwner(publication.Token) {
		return errPrimarySessionConflict
	}

	var envelope struct {
		Data catalogSession `json:"data"`
	}
	if err := json.Unmarshal(publication.Projection, &envelope); err != nil {
		return err
	}
	desired := envelope.Data
	if desired.ID != id || !path.IsAbs(desired.Location.Directory) || publication.Token == "" {
		return errors.New("invalid worker session catalog snapshot")
	}
	if desired.Metadata == nil {
		desired.Metadata = make(map[string]json.RawMessage, 1)
	}
	marker, _ := json.Marshal(publication.Token)
	desired.Metadata[catalogOwnerKey] = marker

	if current == nil {
		if desired.ParentID != "" {
			parent, err := h.primarySession(ctx, http.MethodGet, desired.ParentID, nil)
			if err != nil {
				return err
			}
			if !parent.hasOwner(publication.ParentOwnershipToken) || parent.Location.Directory != desired.Location.Directory {
				return errors.New("worker parent session is not available in the primary catalog")
			}
		}
		payload := struct {
			ID          string                     `json:"id"`
			ParentID    string                     `json:"parentID,omitempty"`
			Title       *string                    `json:"title,omitempty"`
			Agent       json.RawMessage            `json:"agent,omitempty"`
			Model       json.RawMessage            `json:"model,omitempty"`
			Permissions json.RawMessage            `json:"permissions,omitempty"`
			Location    any                        `json:"location,omitempty"`
			Metadata    map[string]json.RawMessage `json:"metadata"`
		}{ID: id, ParentID: desired.ParentID, Title: desired.Title, Agent: desired.Agent, Model: desired.Model, Permissions: desired.Permissions, Metadata: desired.Metadata}
		if desired.ParentID == "" {
			payload.Location = desired.Location
		}
		current, err = h.primarySession(ctx, http.MethodPost, id, payload)
		if err != nil {
			// A lost response is not proof that the native POST failed. Read its durable marker.
			current, _ = h.primarySession(ctx, http.MethodGet, id, nil)
			if current == nil {
				return err
			}
		}
		if !current.hasOwner(publication.Token) {
			return errPrimarySessionConflict
		}
	}
	if current.ParentID != desired.ParentID || current.Location.Directory != desired.Location.Directory {
		return errors.New("primary session catalog identity differs from its worker snapshot")
	}

	patch := make(map[string]any, 3)
	if desired.Title != nil && (current.Title == nil || *current.Title != *desired.Title) {
		patch["title"] = *desired.Title
	}
	archived := len(desired.Time.Archived) != 0 && !bytes.Equal(desired.Time.Archived, []byte("null"))
	currentArchived := len(current.Time.Archived) != 0 && !bytes.Equal(current.Time.Archived, []byte("null"))
	if archived != currentArchived {
		patch["archived"] = archived
	}
	if len(desired.Permissions) != 0 && !bytes.Equal(current.Permissions, desired.Permissions) {
		patch["permissions"] = desired.Permissions
	}
	if !maps.EqualFunc(current.Metadata, desired.Metadata, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		patch["metadata"] = desired.Metadata
	}
	if len(patch) == 0 {
		return nil
	}
	resp, err := h.primaryRequest(ctx, http.MethodPatch, "/api/session/"+url.PathEscape(id), patch)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("primary session PATCH returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (h *Handler) deletePrimarySession(ctx context.Context, id string) error {
	// Native DELETE recursively deletes children. Drain separately owned tombstones
	// first; an unrelated primary child must never be deleted as a side effect.
	resp, err := h.primaryRequest(ctx, http.MethodGet, "/api/session?limit=1&parentID="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	var children struct {
		Data []json.RawMessage `json:"data"`
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return fmt.Errorf("primary child session list returned HTTP %d", resp.StatusCode)
	}
	err = json.NewDecoder(resp.Body).Decode(&children)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if children.Data == nil || len(children.Data) != 0 {
		return errors.New("primary session still has children")
	}
	resp, err = h.primaryRequest(ctx, http.MethodDelete, "/api/session/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("primary session DELETE returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (h *Handler) writeCatalogPublication(w http.ResponseWriter, ctx context.Context, id string) bool {
	published, err := h.store.PublishCatalog(ctx, id, h.applyPrimaryCatalog)
	switch {
	case errors.Is(err, errPrimarySessionConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		http.Error(w, "native primary session registration is pending", http.StatusServiceUnavailable)
	case !published:
		http.Error(w, "session registration was deleted", http.StatusGone)
	default:
		return true
	}
	return false
}
