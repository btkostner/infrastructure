package notifications

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Legacy wire documented at https://github.com/anomalyco/opencode-mobile/blob/246428c2d11069ddac184e84a2802cf412f9e89d/relay/README.md.
// This is not the native /api/experimental/push device protocol.
const wireContext = "OpenCode mobile notifications v2"
const maxPlaintext = 2700 - 12 - 16

var (
	validRef       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	validSessionID = regexp.MustCompile(`^ses[A-Za-z0-9_]{1,197}$`)
	ErrPayload     = errors.New("invalid notification payload")
)

// Payload is the legacy phone's encrypted notification content, never a relay request body.
type Payload struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	SessionID string `json:"sessionID"`
	Status    string `json:"status"`
}

func phonePublicKey(ref, key string) (*ecdh.PublicKey, error) {
	if !validRef.MatchString(ref) || len(key) != base64.StdEncoding.EncodedLen(65) {
		return nil, ErrPairing
	}
	point, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || base64.StdEncoding.EncodeToString(point) != key {
		return nil, ErrPairing
	}
	public, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return nil, ErrPairing
	}
	return public, nil
}

func deriveBinding(ref string, phone *ecdh.PublicKey) (publicKey string, key []byte, err error) {
	server, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	secret, err := server.ECDH(phone)
	if err != nil {
		return "", nil, err
	}
	defer clear(secret)
	key, err = hkdf.Key(sha256.New, secret, []byte(ref), wireContext, 32)
	return base64.StdEncoding.EncodeToString(server.PublicKey().Bytes()), key, err
}

func (p Payload) plaintext() ([]byte, error) {
	if !validSessionID.MatchString(p.SessionID) {
		return nil, ErrPayload
	}
	var fallback string
	switch p.Status {
	case "succeeded":
		fallback = "Finished."
	case "failed":
		fallback = "Stopped because of an error."
	case "interrupted":
		fallback = "Stopped before finishing."
	default:
		return nil, ErrPayload
	}
	p.Title = clip(p.Title, 80, "OpenCode")
	p.Body = clip(p.Body, 300, fallback)
	plain, err := json.Marshal(p)
	if err != nil || len(plain) > maxPlaintext {
		return nil, ErrPayload
	}
	return plain, nil
}

func clip(text string, limit int, fallback string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return fallback
	}
	n := 0
	for i := range text {
		if n == limit {
			// Leave one code point for the ellipsis.
			cut := strings.TrimRight(string([]rune(text[:i])[:limit-1]), " .,;:!?-")
			return cut + "…"
		}
		n++
	}
	return text
}

func seal(b *binding, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(b.Key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	box := gcm.Seal(nil, nil, plaintext, []byte(wireContext+":"+b.Ref))
	return json.Marshal(struct {
		Box string `json:"box"`
	}{base64.StdEncoding.EncodeToString(box)})
}
