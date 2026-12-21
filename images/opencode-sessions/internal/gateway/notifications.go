package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/notifications"
)

type notificationGateway struct {
	sender *notifications.Sender
}

func (h *Handler) EnableNotifications(sender *notifications.Sender) {
	h.notifications = &notificationGateway{sender: sender}
}

func (h *Handler) isNotificationPairing(r *http.Request) bool {
	return r.URL.Path == notifications.PairingPath
}


func (h *Handler) handleNotificationPairing(w http.ResponseWriter, r *http.Request) {
	if h.notifications == nil || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	h.notifications.sender.PairingHandler().ServeHTTP(w, r)
}

// preparePromptNotification removes the private callback from the worker request.
func (h *Handler) preparePromptNotification(body []byte) ([]byte, string, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil { return nil, "", err }
	var metadata map[string]json.RawMessage
	if raw := request["metadata"]; len(raw) == 0 || string(raw) == "null" { return body, "", nil }
	if err := json.Unmarshal(request["metadata"], &metadata); err != nil { return nil, "", err }
	if metadata == nil || len(metadata["notification"]) == 0 { return body, "", nil }
	var notification map[string]json.RawMessage
	if err := json.Unmarshal(metadata["notification"], &notification); err != nil { return nil, "", err }
	if notification == nil { return nil, "", errors.New("invalid notification metadata") }
	var callback string
	if raw := notification["callbackURL"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &callback); err != nil || callback == "" || h.notifications == nil { return nil, "", errors.New("invalid callback") }
		if err := h.notifications.sender.ValidateCallback(callback); err != nil { return nil, "", err }
		delete(notification, "callbackURL")
	}
	if len(notification) == 0 { delete(metadata, "notification") } else {
		encoded, err := json.Marshal(notification); if err != nil { return nil, "", err }; metadata["notification"] = encoded
	}
	if len(metadata) == 0 { delete(request, "metadata") } else {
		encoded, err := json.Marshal(metadata); if err != nil { return nil, "", err }; request["metadata"] = encoded
	}
	encoded, err := json.Marshal(request)
	return encoded, callback, err
}

func (h *Handler) reconcileAcceptedPrompt(ctx context.Context, root session.Root, ip, generation, password string, op session.Operation) error {
	if h.notifications == nil || op.NotificationBinding == "" { return h.store.SettleAcceptedPrompt(ctx, root.ID, op.NativeID) }
	base := "/api/session/" + url.PathEscape(op.Subject) + "/message"
	prompt, err := h.native(ctx, ip, http.MethodGet, base+"/"+url.PathEscape(op.NativeID), nil, root.ID, generation, password)
	if err != nil { return nil }
	defer prompt.Body.Close()
	if prompt.StatusCode != http.StatusOK { return nil }
	var user struct { Data struct { ID string `json:"id"`; SessionID string `json:"sessionID"`; Type string `json:"type"`; Time struct { Created time.Time `json:"created"` } `json:"time"` } `json:"data"` }
	if err = json.NewDecoder(prompt.Body).Decode(&user); err != nil || user.Data.ID != op.NativeID || user.Data.SessionID != op.Subject || user.Data.Type != "user" || user.Data.Time.Created.IsZero() { return nil }
	idle, err := h.native(ctx, ip, http.MethodGet, base+"?type=idle&order=desc&limit=100", nil, root.ID, generation, password)
	if err != nil { return nil }
	defer idle.Body.Close()
	if idle.StatusCode != http.StatusOK { return nil }
	var timeline struct { Data []struct { Type string `json:"type"`; Time struct { Created time.Time `json:"created"` } `json:"time"`; Outcome string `json:"outcome"` } `json:"data"` }
	if err = json.NewDecoder(idle.Body).Decode(&timeline); err != nil { return nil }
	for _, marker := range timeline.Data {
		if marker.Type != "idle" || marker.Time.Created.IsZero() || marker.Outcome == "" || !marker.Time.Created.After(user.Data.Time.Created) { continue }
		if err = h.store.RecordPromptCompletion(ctx, root.ID, op.Subject, op.NativeID, marker.Outcome); err != nil && !errors.Is(err, pgx.ErrNoRows) { return err }
		delivery, err := h.store.ClaimPromptNotification(ctx, root.ID, op.Subject, op.NativeID)
		if errors.Is(err, session.ErrNoNotification) { return nil }
		if err != nil { return err }
		payload := notifications.Payload{Title: "OpenCode", SessionID: delivery.SessionID, Status: delivery.Outcome}
		switch delivery.Outcome { case "succeeded": payload.Body = "Finished."; case "failed": payload.Body = "Stopped because of an error."; case "interrupted": payload.Body = "Stopped before finishing."; default: return errors.New("invalid native terminal outcome") }
		_, _ = h.notifications.sender.Send(ctx, delivery.CallbackURL, payload)
		return nil
	}
	return nil
}
