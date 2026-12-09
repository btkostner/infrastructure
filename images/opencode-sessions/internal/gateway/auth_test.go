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
	r := httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	if !authenticated(r, "secret") {
		t.Fatal("valid native Basic credentials rejected")
	}
}
func TestNativeSessionCookieAcceptedAndExpires(t *testing.T) {
	password := "secret"
	expires := fmt.Sprint(time.Now().Add(time.Hour).Unix())
	key := hmac.New(sha256.New, []byte(password))
	_, _ = key.Write([]byte("opencode-session-v1"))
	signature := hmac.New(sha256.New, key.Sum(nil))
	_, _ = signature.Write([]byte(expires))
	token := expires + "." + base64.RawURLEncoding.EncodeToString(signature.Sum(nil))
	r := httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.AddCookie(&http.Cookie{Name: "opencode_session", Value: token})
	if !authenticated(r, password) {
		t.Fatal("valid native session cookie rejected")
	}
	expired := fmt.Sprint(time.Now().Add(-time.Hour).Unix())
	r = httptest.NewRequest("GET", "https://opencode-pilot.btkostner.network/api/info", nil)
	r.AddCookie(&http.Cookie{Name: "opencode_session", Value: expired + "." + base64.RawURLEncoding.EncodeToString(signature.Sum(nil))})
	if authenticated(r, password) {
		t.Fatal("expired native session cookie accepted")
	}
}
