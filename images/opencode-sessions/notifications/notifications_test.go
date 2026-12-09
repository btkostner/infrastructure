package notifications

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixedResolver struct {
	ips []netip.Addr
	err error
}

func (f fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return f.ips, f.err
}

type fixtureDialer struct{ addr string }

func (f fixtureDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, f.addr)
}
func fixtureRelay(t *testing.T, status int, redirect string, bodies *[][]byte) (*Relay, *httptest.Server, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, b)
		if redirect != "" {
			w.Header().Set("Location", redirect)
			w.WriteHeader(302)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(serverURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	host := net.JoinHostPort("example.com", port)
	cert, err := x509.ParseCertificate(server.Certificate().Raw)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &Relay{Origins: map[string]struct{}{"https://" + host: {}}, Resolver: fixedResolver{ips: []netip.Addr{netip.MustParseAddr("8.8.8.8")}}, Dialer: fixtureDialer{addr: serverURL.Host}, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, server, host
}
func TestPairingEncryptionAndRestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "private", "registry.json")
	registry, err := OpenRegistry(state)
	if err != nil {
		t.Fatal(err)
	}
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ref := "123e4567-e89b-12d3-a456-426614174000"
	phoneKey := base64.StdEncoding.EncodeToString(phone.PublicKey().Bytes())
	var bodies [][]byte
	relay, _, host := fixtureRelay(t, 202, "", &bodies)
	sender := &Sender{Registry: registry, Relay: relay}
	callback := "https://" + host + "/v2/notify/fixture_capability"
	serverKey, err := sender.Pair(callback, ref, phoneKey)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fileMode(t, state); mode != 0600 {
		t.Fatalf("registry mode %o", mode)
	}
	registry, err = OpenRegistry(state)
	if err != nil {
		t.Fatal(err)
	}
	sender.Registry = registry
	retry, err := sender.Pair(callback, ref, phoneKey)
	if err != nil || retry != serverKey {
		t.Fatalf("restart renewal changed key: %v", err)
	}
	serverPub, err := ecdh.P256().NewPublicKey(decodeKey(t, serverKey))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := phone.ECDH(serverPub)
	if err != nil {
		t.Fatal(err)
	}
	key, err := hkdf.Key(sha256.New, shared, []byte(ref), wireContext, 32)
	if err != nil {
		t.Fatal(err)
	}
	status, err := sender.Send(context.Background(), callback, Payload{Title: "A useful result", Body: "Finished safely.", SessionID: "sesfixture_1", Status: "succeeded"})
	if err != nil || status != 202 {
		t.Fatalf("send status %d: %v", status, err)
	}
	var envelope struct {
		Box string `json:"box"`
	}
	if err = json.Unmarshal(bodies[len(bodies)-1], &envelope); err != nil {
		t.Fatal(err)
	}
	box, err := base64.StdEncoding.Strict().DecodeString(envelope.Box)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCMWithRandomNonce(block)
	plain, err := gcm.Open(nil, nil, box, []byte(wireContext+":"+ref))
	if err != nil {
		t.Fatal(err)
	}
	var got Payload
	if err = json.Unmarshal(plain, &got); err != nil {
		t.Fatal(err)
	}
	want := Payload{Title: "A useful result", Body: "Finished safely.", SessionID: "sesfixture_1", Status: "succeeded"}
	if got != want {
		t.Fatalf("decrypted payload %#v, want %#v", got, want)
	}
	if _, err = sender.Pair(callback, ref, base64.StdEncoding.EncodeToString(mustPhoneKey(t))); err == nil {
		t.Fatal("different device key reused callback")
	}
}
func TestPairingHandlerAndPrivateAuthentication(t *testing.T) {
	var bodies [][]byte
	relay, _, host := fixtureRelay(t, 202, "", &bodies)
	registry, _ := OpenRegistry(filepath.Join(t.TempDir(), "state.json"))
	sender := &Sender{Registry: registry, Relay: relay}
	phone, _ := ecdh.P256().GenerateKey(rand.Reader)
	ref := "123e4567-e89b-12d3-a456-426614174000"
	callback := "https://" + host + "/v2/notify/capability"
	input := map[string]any{"input": map[string]string{"callbackURL": callback, "ref": ref, "publicKey": base64.StdEncoding.EncodeToString(phone.PublicKey().Bytes())}}
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest(http.MethodPost, PairingPath, strings.NewReader(string(raw)))
	res := httptest.NewRecorder()
	sender.PairingHandler().ServeHTTP(res, req)
	if res.Code != 200 {
		t.Fatalf("pair response %d: %s", res.Code, res.Body.String())
	}
	var response struct {
		Output struct {
			PublicKey string `json:"publicKey"`
		} `json:"output"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil || response.Output.PublicKey == "" {
		t.Fatalf("invalid public response: %v", err)
	}
	private := sender.PrivateHandler("dedicated-secret")
	call := func(auth string) {
		r := httptest.NewRequest(http.MethodPost, PrivatePath+"post", strings.NewReader(`{"callbackURL":"`+callback+`","payload":{"title":"x","body":"y","sessionID":"sesfixture_1","status":"succeeded"}}`))
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		private.ServeHTTP(w, r)
	}
	call("")
	if len(bodies) != 0 {
		t.Fatal("unauthorized request delivered notification")
	}
	call("Bearer dedicated-secret")
	if len(bodies) != 1 {
		t.Fatalf("authorized sender delivered %d requests", len(bodies))
	}
}
func TestUnpairedFallbackRedirectAndSSRF(t *testing.T) {
	var bodies [][]byte
	relay, _, host := fixtureRelay(t, 410, "", &bodies)
	callback := "https://" + host + "/v1/notify/capability"
	status, err := relay.Post(context.Background(), callback, []byte(`{}`))
	if err != nil || status != 410 {
		t.Fatalf("fallback: %d %v", status, err)
	}
	if string(bodies[0]) != "{}" {
		t.Fatalf("generic payload was %s", bodies[0])
	}
	if _, err = relay.validate("http://" + host + "/v2/notify/capability"); err == nil {
		t.Fatal("accepted HTTP relay")
	}
	if _, err = relay.validate("https://" + host + "/v2/notify/capability?next=https://example.com"); err == nil {
		t.Fatal("accepted query redirect")
	}
	redirectBodies := [][]byte{}
	redirectRelay, _, redirectHost := fixtureRelay(t, 302, "https://example.com/", &redirectBodies)
	status, err = redirectRelay.Post(context.Background(), "https://"+redirectHost+"/v2/notify/capability", []byte(`{}`))
	if err == nil || status != 302 || len(redirectBodies) != 1 {
		t.Fatalf("redirect not refused: %d %v", status, err)
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.1.1", "::1", "fd00::1", "100.64.0.1"} {
		if !blockedIP(netip.MustParseAddr(ip)) {
			t.Errorf("private address not blocked: %s", ip)
		}
	}
	ssrf := *relay
	ssrf.Resolver = fixedResolver{ips: []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}}
	before := len(bodies)
	_, err = ssrf.Post(context.Background(), callback, []byte(`{}`))
	if err == nil || len(bodies) != before {
		t.Fatal("mixed public/private DNS result was dialed")
	}
}
func TestRenewalFollowsLatestCallback(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	registry, _ := OpenRegistry(state)
	phone, _ := ecdh.P256().GenerateKey(rand.Reader)
	ref := "123e4567-e89b-12d3-a456-426614174000"
	pub := base64.StdEncoding.EncodeToString(phone.PublicKey().Bytes())
	now := time.Now()
	first := "https://relay.example/v2/notify/one"
	second := "https://relay.example/v2/notify/two"
	if _, err := registry.Pair(first, ref, pub, now); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Pair(second, ref, pub, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, err := registry.current(first, now.Add(2*time.Minute)); err != nil || got != second {
		t.Fatalf("current callback %q, %v; want renewal", got, err)
	}
}
func TestGoneCallbackRemovesOnlyMatchingPairing(t *testing.T) {
	var bodies [][]byte
	relay, _, host := fixtureRelay(t, 410, "", &bodies)
	registry, err := OpenRegistry(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ref := "123e4567-e89b-12d3-a456-426614174000"
	callback := "https://" + host + "/v2/notify/gone"
	sender := &Sender{Registry: registry, Relay: relay}
	if _, err = sender.Pair(callback, ref, base64.StdEncoding.EncodeToString(phone.PublicKey().Bytes())); err != nil {
		t.Fatal(err)
	}
	if _, err = sender.Send(context.Background(), callback, Payload{SessionID: "sesfixture_1", Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if row, err := registry.get(callback, time.Now()); err != nil || row != nil {
		t.Fatalf("gone binding remains: %v", err)
	}
	if len(bodies) != 1 || !strings.HasPrefix(string(bodies[0]), `{"box":`) {
		t.Fatalf("paired callback was not encrypted: %s", bodies)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}
func decodeKey(t *testing.T, key string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func mustPhoneKey(t *testing.T) []byte {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey().Bytes()
}
