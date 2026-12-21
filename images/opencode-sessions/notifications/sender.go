package notifications

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const PairingPath = "/api/rpc/mobile-notifications/pair"
const PrivatePath = "/_internal/notifications/"

type Sender struct {
	Registry *Registry
	Relay    *Relay
}

func (s *Sender) ValidateCallback(callbackURL string) error {
	_, err := s.Relay.validate(callbackURL)
	return err
}

func (s *Sender) Pair(callbackURL, ref, publicKey string) (string, error) {
	if err := s.ValidateCallback(callbackURL); err != nil {
		return "", err
	}
	return s.Registry.Pair(callbackURL, ref, publicKey, time.Now())
}
func (s *Sender) Current(callbackURL string) string {
	current, err := s.Registry.current(callbackURL, time.Now())
	if err != nil { return "" }
	return current
}

// Send seals for the paired callback; unknown callbacks receive only a generic relay request.
func (s *Sender) Send(ctx context.Context, callbackURL string, payload Payload) (int, error) {
	if err := s.ValidateCallback(callbackURL); err != nil { return 0, err }
	current, err := s.Registry.current(callbackURL, time.Now())
	if err != nil { return 0, err }
	row, err := s.Registry.get(current, time.Now())
	if err != nil { return 0, err }
	body := []byte("{}")
	if row != nil {
		plain, e := payload.plaintext()
		if e != nil { return 0, e }
		body, err = seal(row, plain)
		if err != nil { return 0, err }
	}
	status, err := s.Relay.Post(ctx, current, body)
	if status == 410 && row != nil {
		if removeErr := s.Registry.removeMatching(current, row); removeErr != nil { return status, removeErr }
	}
	return status, err
}

type pairEnvelope struct {
	Input struct {
		CallbackURL string `json:"callbackURL"`
		Ref         string `json:"ref"`
		PublicKey   string `json:"publicKey"`
	} `json:"input"`
}

// PairingHandler composes with the coordinator's ordinary authenticated client routes.
func (s *Sender) PairingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PairingPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var request pairEnvelope
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dec.Decode(&request) != nil || request.Input.CallbackURL == "" || request.Input.Ref == "" || request.Input.PublicKey == "" {
			http.Error(w, "invalid pairing input", http.StatusBadRequest)
			return
		}
		var extra any
		if dec.Decode(&extra) != io.EOF {
			http.Error(w, "invalid pairing input", http.StatusBadRequest)
			return
		}
		key, err := s.Pair(request.Input.CallbackURL, request.Input.Ref, request.Input.PublicKey)
		if errors.Is(err, ErrConflict) {
			http.Error(w, "pairing conflict", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "pairing failed", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"output": map[string]string{"publicKey": key}})
	})
}

type sendEnvelope struct {
	CallbackURL string  `json:"callbackURL"`
	Payload     Payload `json:"payload"`
}

// PrivateHandler is optional. Prefer in-process Send; when exposed, give it a dedicated unguessable token and private listener.
func (s *Sender) PrivateHandler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		provided, ok := strings.CutPrefix(header, "Bearer ")
		if !ok || token == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case PrivatePath + "current":
			var input struct {
				CallbackURL string `json:"callbackURL"`
			}
			if !decodeBody(w, r, &input) || input.CallbackURL == "" {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"callbackURL": s.Current(input.CallbackURL)})
			return
		case PrivatePath + "post":
			var input sendEnvelope
			if !decodeBody(w, r, &input) || input.CallbackURL == "" {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			status, _ := s.Send(r.Context(), input.CallbackURL, input.Payload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]int{"status": status})
		default:
			http.NotFound(w, r)
		}
	})
}
func decodeBody(w http.ResponseWriter, r *http.Request, out any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil {
		return false
	}
	var extra any
	return dec.Decode(&extra) == io.EOF
}
