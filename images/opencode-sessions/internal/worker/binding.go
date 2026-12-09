package worker

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	BindingPath           = "/bind"
	PodUIDHeader           = "X-OpenCode-Worker-Pod-UID"
	BindingChallengeHeader = "X-OpenCode-Worker-Challenge"
	bindingDomain          = "opencode-worker-bind-ed25519-v1"
	maxBindingLifetime     = 2 * time.Minute
)

type Binding struct {
	RootID    string    `json:"rootID"`
	Role      string    `json:"role"`
	Source    string    `json:"source"`
	Password  string    `json:"password"`
	PodUID    string    `json:"podUID"`
	Challenge string    `json:"challenge"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type SignedBinding struct {
	Binding   Binding `json:"binding"`
	Signature string  `json:"signature"`
}

type BindingSigner struct{ private ed25519.PrivateKey }

func NewBindingSigner(master string) BindingSigner {
	mac := hmac.New(sha256.New, []byte(master))
	_, _ = mac.Write([]byte(bindingDomain))
	return BindingSigner{private: ed25519.NewKeyFromSeed(mac.Sum(nil))}
}

func (s BindingSigner) PublicKey() string {
	return base64.RawURLEncoding.EncodeToString(s.private.Public().(ed25519.PublicKey))
}

func BindingPublicKey(master string) string { return NewBindingSigner(master).PublicKey() }

func (s BindingSigner) Sign(binding Binding) (SignedBinding, error) {
	body, err := json.Marshal(binding)
	if err != nil {
		return SignedBinding{}, err
	}
	return SignedBinding{Binding: binding, Signature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.private, body))}, nil
}

type bindingVerifier struct {
	podUID string
	public ed25519.PublicKey
	mu sync.Mutex
	challenge string
	used bool
}

func newBindingVerifier(podUID, public string) *bindingVerifier {
	key, err := base64.RawURLEncoding.DecodeString(public)
	if err != nil || len(key) != ed25519.PublicKeySize || podUID == "" {
		return nil
	}
	return &bindingVerifier{podUID: podUID, public: ed25519.PublicKey(key)}
}

func (s *Server) bind(w http.ResponseWriter, r *http.Request) {
	if s.binding == nil {
		http.Error(w, "native worker binding is not configured", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.binding.mu.Lock()
		defer s.binding.mu.Unlock()
		if s.binding.challenge == "" || s.binding.used {
			s.binding.challenge = rand.Text()
			s.binding.used = false
		}
		w.Header().Set(PodUIDHeader, s.binding.podUID)
		w.Header().Set(BindingChallengeHeader, s.binding.challenge)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		var request SignedBinding
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil || request.Binding.RootID == "" || request.Binding.Role != "worker" || request.Binding.Source == "" || request.Binding.Password == "" {
			http.Error(w, "invalid worker binding", http.StatusBadRequest)
			return
		}
		body, err := json.Marshal(request.Binding)
		signature, signatureErr := base64.RawURLEncoding.DecodeString(request.Signature)
		if err != nil || signatureErr != nil || !ed25519.Verify(s.binding.public, body, signature) {
			http.Error(w, "invalid worker binding signature", http.StatusUnauthorized)
			return
		}
		binding := request.Binding
		now := time.Now()
		s.binding.mu.Lock()
		defer s.binding.mu.Unlock()
		if binding.PodUID != s.binding.podUID || binding.Challenge == "" || binding.Challenge != s.binding.challenge || s.binding.used || !binding.ExpiresAt.After(now) || binding.ExpiresAt.After(now.Add(maxBindingLifetime)) {
			http.Error(w, "worker binding is expired, replayed, or targets another Pod", http.StatusConflict)
			return
		}
		s.initMu.Lock()
		defer s.initMu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.id != "" && (s.id != binding.RootID || s.source != binding.Source || !hmac.Equal([]byte(s.password), []byte(binding.Password))) {
			http.Error(w, "worker is already bound to another root", http.StatusConflict)
			return
		}
		if s.process != nil && (s.process.source != binding.Source || s.id != binding.RootID) {
			http.Error(w, "running worker cannot change binding", http.StatusConflict)
			return
		}
		if s.id == "" {
			if err := s.persistBinding(binding); err != nil {
				http.Error(w, "cannot persist worker binding", http.StatusInternalServerError)
				return
			}
			s.id, s.source, s.password = binding.RootID, binding.Source, binding.Password
		}
		s.binding.used = true
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) persistBinding(binding Binding) error {
	if err := os.MkdirAll(s.data, 0755); err != nil { return err }
	path := filepath.Join(s.data, ".opencode-worker-binding.json")
	body, err := json.Marshal(binding)
	if err != nil { return err }
	temp := path + "." + rand.Text()
	if err = os.WriteFile(temp, body, 0600); err != nil { return err }
	if err = os.Rename(temp, path); err != nil { _ = os.Remove(temp); return err }
	return nil
}

func (s *Server) loadBinding() {
	if s.binding == nil { return }
	body, err := os.ReadFile(filepath.Join(s.data, ".opencode-worker-binding.json"))
	if err != nil { return }
	var binding Binding
	if json.Unmarshal(body, &binding) != nil || binding.Role != "worker" || binding.PodUID != s.binding.podUID || binding.RootID == "" || binding.Source == "" || binding.Password == "" { return }
	s.id, s.source, s.password = binding.RootID, binding.Source, binding.Password
}

func (s *Server) persistCheckoutIdentity(in Init) error {
	marker := filepath.Join(s.data, ".opencode-worker.json")
	want, err := json.Marshal(struct { ID string `json:"id"`; Source string `json:"source"` }{in.ID, in.Source})
	if err != nil { return err }
	got, err := os.ReadFile(marker)
	if err != nil { return err }
	if string(got) != string(want) { return errors.New("checkout identity changed") }
	return nil
}
