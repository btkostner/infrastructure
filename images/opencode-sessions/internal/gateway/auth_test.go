package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNativeBasicAuthAccepted(t *testing.T) {
	h := &Handler{cfg: Config{FrontPassword:"secret", PilotURL:"https://opencode-pilot.btkostner.network"}}
	r := httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	if !h.authorized(r) { t.Fatal("valid native Basic credentials rejected") }
}
func TestNativeSessionCookieAcceptedAndExpires(t *testing.T) {
	password := "secret"
	expires := fmt.Sprint(time.Now().Add(time.Hour).Unix())
	token := sessionToken(password, expires)
	h := &Handler{cfg: Config{FrontPassword:password, PilotURL:"https://opencode-pilot.btkostner.network"}}
	r := httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.AddCookie(&http.Cookie{Name:"opencode_session", Value:token})
	if !h.authorized(r) { t.Fatal("valid native session cookie rejected") }
	expired := fmt.Sprint(time.Now().Add(-time.Hour).Unix())
	r = httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.AddCookie(&http.Cookie{Name:"opencode_session", Value:sessionToken(password, expired)})
	if h.authorized(r) { t.Fatal("expired native session cookie accepted") }
}
func sessionToken(password, expires string) string {
	key := hmac.New(sha256.New, []byte(password)); _, _ = key.Write([]byte("opencode-session-v1"))
	signature := hmac.New(sha256.New, key.Sum(nil)); _, _ = signature.Write([]byte(expires))
	return expires+"."+base64.RawURLEncoding.EncodeToString(signature.Sum(nil))
}
