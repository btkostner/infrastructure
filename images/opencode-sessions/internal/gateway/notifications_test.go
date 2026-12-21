package gateway

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btkostner/infrastructure/images/opencode-sessions/notifications"
)


func TestPromptCallbackIsKeptOutOfWorkerRequest(t *testing.T) {
	h := &Handler{notifications: &notificationGateway{sender: &notifications.Sender{Relay: &notifications.Relay{Origins: map[string]struct{}{"https://opencode-notify-relay.anomalyco.workers.dev": {}}}}}}
	body := []byte(`{"id":"msg_native","text":"hello","metadata":{"notification":{"callbackURL":"https://opencode-notify-relay.anomalyco.workers.dev/v2/notify/capability"},"client":"preserved"}}`)
	workerBody, callback, err := h.preparePromptNotification(body)
	if err != nil { t.Fatal(err) }
	if callback != "https://opencode-notify-relay.anomalyco.workers.dev/v2/notify/capability" { t.Fatalf("callback = %q", callback) }
	if strings.Contains(string(workerBody), "callbackURL") || strings.Contains(string(workerBody), "capability") || strings.Contains(string(workerBody), "publicKey") || strings.Contains(string(workerBody), "ref") {
		t.Fatalf("worker request leaked notification pairing data: %s", workerBody)
	}
	var got map[string]any
	if err = json.Unmarshal(workerBody, &got); err != nil { t.Fatal(err) }
	metadata := got["metadata"].(map[string]any)
	if metadata["client"] != "preserved" { t.Fatalf("non-notification metadata was lost: %#v", metadata) }
}

func TestPairingRouteRequiresAuthenticatedClient(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword: "secret"}}
	r := httptest.NewRequest("POST", notifications.PairingPath, strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 { t.Fatalf("unauthenticated pairing status = %d, want 401", w.Code) }
}
func TestAuthenticatedPairingRunsInCoordinator(t *testing.T) {
	registry, err := notifications.OpenRegistry(filepath.Join(t.TempDir(), "registry.json"))
	if err != nil { t.Fatal(err) }
	sender := &notifications.Sender{Registry: registry, Relay: &notifications.Relay{Origins: map[string]struct{}{"https://opencode-notify-relay.anomalyco.workers.dev": {}}}}
	h := &Handler{cfg: Config{FrontPassword: "secret"}, notifications: &notificationGateway{sender: sender}}
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil { t.Fatal(err) }
	input := `{"input":{"callbackURL":"https://opencode-notify-relay.anomalyco.workers.dev/v2/notify/capability","ref":"123e4567-e89b-12d3-a456-426614174000","publicKey":"` + base64.StdEncoding.EncodeToString(phone.PublicKey().Bytes()) + `"}}`
	r := httptest.NewRequest("POST", notifications.PairingPath, strings.NewReader(input))
	r.SetBasicAuth("opencode", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"publicKey"`) { t.Fatalf("authenticated pairing response = %d %s", w.Code, w.Body) }
}



func TestPromptCallbackRejectsUnapprovedOrigin(t *testing.T) {
	h := &Handler{notifications: &notificationGateway{sender: &notifications.Sender{Relay: &notifications.Relay{Origins: map[string]struct{}{"https://opencode-notify-relay.anomalyco.workers.dev": {}}}}}}
	body := []byte(`{"id":"msg_native","metadata":{"notification":{"callbackURL":"https://attacker.invalid/v2/notify/x"}}}`)
	if _, _, err := h.preparePromptNotification(body); err == nil { t.Fatal("unapproved callback origin was accepted") }
}
