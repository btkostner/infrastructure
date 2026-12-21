package worker

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	Username            = "worker"
	Port                = "4097"
	GenerationHeader    = "X-OpenCode-Worker-Generation"
	TrustedHostHeader   = "X-OpenCode-Trusted-Host"
)

func Secret(master, rootID string) string {
	mac := hmac.New(sha256.New, []byte(master))
	_, _ = mac.Write([]byte(rootID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

type Init struct {
	ID     string `json:"id"`
	Source string `json:"source"`
}

type nativeProcess struct {
	generation string
	source     string
	cmd        *exec.Cmd
	ready      bool
}

type Server struct {
	id, source, password string
	bindIP, data         string
	binding              *bindingVerifier
	target               *url.URL
	transport            *http.Transport
	initMu               sync.Mutex
	mu                   sync.RWMutex
	process              *nativeProcess
}

func New() *Server {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	s := &Server{
		id:        os.Getenv("OPENCODE_WORKER_ID"),
		password:  os.Getenv("OPENCODE_PASSWORD"),
		bindIP:    os.Getenv("OPENCODE_WORKER_BIND_IP"),
		data:      "/data",
		target:    &url.URL{Scheme: "http", Host: "127.0.0.1:4096"},
		transport: transport,
	}
	if s.id == "" && s.password == "" {
		s.binding = newBindingVerifier(os.Getenv("OPENCODE_WORKER_POD_UID"), os.Getenv("OPENCODE_WORKER_BIND_PUBLIC_KEY"))
		s.loadBinding()
	}
	return s
}

func (s *Server) Run(ctx context.Context) error {
	if s.binding != nil {
		s.bindIP = "0.0.0.0"
	}
	if s.binding == nil && (s.id == "" || s.password == "") {
		return errors.New("worker requires legacy credentials or native binding configuration")
	}
	if s.binding == nil {
		ip, err := netip.ParseAddr(s.bindIP)
		if err != nil || ip.IsUnspecified() || ip.IsLoopback() {
			return errors.New("OPENCODE_WORKER_BIND_IP must be a non-loopback Pod IP")
		}
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(s.bindIP, Port),
		Handler:           s.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() {
		s.mu.RLock()
		if s.process != nil {
			_ = s.process.cmd.Process.Kill()
		}
		s.mu.RUnlock()
		_ = srv.Close()
	})
	defer stop()
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) handler() http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: generationTransport{s},
		Rewrite: func(r *httputil.ProxyRequest) {
			trustedHost := ""
			if isPTYTerminalRoute(r.In) {
				trustedHost = r.In.Header.Get(TrustedHostHeader)
			}
			r.SetURL(s.target)
			r.Out.Header.Del(GenerationHeader)
			r.Out.Header.Del(TrustedHostHeader)
			r.Out.Header.Del(PodUIDHeader)
			r.Out.Header.Del(BindingChallengeHeader)
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("X-Forwarded-Authorization")
			if trustedHost != "" && validTrustedHost(trustedHost) { r.Out.Host = trustedHost }
			r.Out.SetBasicAuth("opencode", s.password)
			if query := r.Out.URL.Query(); query.Has("auth_token") {
				query.Del("auth_token")
				r.Out.URL.RawQuery = query.Encode()
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errGeneration) {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "native server unavailable", http.StatusBadGateway)
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(BindingPath, s.bind)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/readyz", s.authenticate(http.HandlerFunc(s.ready)))
	mux.Handle("/init", s.authenticate(http.HandlerFunc(s.initialize)))
	mux.Handle("/", s.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation := r.Header.Get(GenerationHeader)
		if generation == "" {
			http.Error(w, "missing worker generation", http.StatusServiceUnavailable)
			return
		}
		ctx := context.WithValue(r.Context(), generationKey{}, generation)
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})))
	return mux
}

func (s *Server) checkout(ctx context.Context, in Init) (string, error) {
	root := filepath.Join(s.data, "source")
	info, err := os.Lstat(root)
	if err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("existing source checkout is not a plain directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	} else {
		temp := filepath.Join(s.data, ".source-"+rand.Text())
		cmd := exec.CommandContext(ctx, "git", "clone", "--", in.Source, temp)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(temp)
			return "", errors.New("git clone failed: " + string(output))
		}
		if err := os.Rename(temp, root); err != nil {
			_ = os.RemoveAll(temp)
			return "", err
		}
	}
	remote, err := exec.CommandContext(ctx, "git", "-C", root, "remote", "get-url", "origin").Output()
	if err != nil || strings.TrimSpace(string(remote)) != in.Source {
		return "", errors.New("existing checkout does not match requested source")
	}
	canonical, err := filepath.EvalSymlinks(root)
	parent, parentErr := filepath.EvalSymlinks(s.data)
	if err != nil || parentErr != nil || canonical != filepath.Join(parent, "source") {
		return "", errors.New("source checkout resolves outside its canonical path")
	}
	marker := filepath.Join(s.data, ".opencode-worker.json")
	expected, _ := json.Marshal(struct {
		ID     string `json:"id"`
		Source string `json:"source"`
	}{in.ID, in.Source})
	if raw, err := os.ReadFile(marker); err == nil {
		if string(raw) != string(expected) {
			return "", errors.New("persistent checkout belongs to another worker identity")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		temp := marker + "." + rand.Text()
		if err := os.WriteFile(temp, expected, 0600); err != nil {
			return "", err
		}
		if err := os.Rename(temp, marker); err != nil {
			_ = os.Remove(temp)
			return "", err
		}
	} else {
		return "", err
	}
	if err = os.MkdirAll(filepath.Join(s.data, "worktrees"), 0755); err != nil {
		return "", err
	}
	return root, nil
}



func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, got, ok := r.BasicAuth()
		if !ok || user != Username || s.id == "" || s.password == "" || !hmac.Equal([]byte(got), []byte(s.password)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) initialize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in Init
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.ID == "" || in.Source == "" {
		http.Error(w, "invalid initialization", http.StatusBadRequest)
		return
	}
	s.initMu.Lock()
	defer s.initMu.Unlock()
	s.mu.RLock()
	id, source := s.id, s.source
	s.mu.RUnlock()
	if id != in.ID || source != "" && source != in.Source {
		http.Error(w, "worker incarnation mismatch", http.StatusConflict)
		return
	}
	root, err := s.checkout(r.Context(), in)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err = s.persistCheckoutIdentity(in); err != nil {
		http.Error(w, "cannot persist checkout identity", http.StatusInternalServerError)
		return
	}
	process, err := s.start(r.Context(), root, in.Source)
	if err != nil {
		http.Error(w, "cannot start native server", http.StatusBadGateway)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.probe(ctx) == process.generation {
			s.mu.Lock()
			if s.process == process {
				s.source = in.Source
				process.ready = true
				w.Header().Set(GenerationHeader, process.generation)
				if s.binding != nil {
					w.Header().Set(PodUIDHeader, s.binding.podUID)
				}
				w.WriteHeader(http.StatusNoContent)
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			break
		}
		select {
		case <-ctx.Done():
			http.Error(w, "native server failed readiness", http.StatusGatewayTimeout)
			return
		case <-ticker.C:
		}
		s.mu.RLock()
		running := s.process == process
		s.mu.RUnlock()
		if !running {
			break
		}
	}
	http.Error(w, "native server exited during initialization", http.StatusBadGateway)
}

func (s *Server) start(ctx context.Context, root, source string) (*nativeProcess, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.process != nil {
		if s.process.source != source {
			return nil, errors.New("running native server source does not match the requested checkout")
		}
		return s.process, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command("/usr/local/bin/opencode", "serve", "--hostname", s.target.Hostname(), "--port", s.target.Port())
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "OPENCODE_PASSWORD="+s.password, "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	process := &nativeProcess{generation: rand.Text(), source: source, cmd: cmd}
	s.process = process
	go func() {
		_ = cmd.Wait()
		s.mu.Lock()
		s.transport.CloseIdleConnections()
		s.process = nil
		s.mu.Unlock()
	}()
	return process, nil
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.RLock()
	process := s.process
	ready := process != nil && process.ready
	s.mu.RUnlock()
	expected := r.Header.Get(GenerationHeader)
	if !ready || expected != "" && process.generation != expected || s.probe(r.Context()) != process.generation {
		http.Error(w, "native server unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set(GenerationHeader, process.generation)
	if s.binding != nil {
		w.Header().Set(PodUIDHeader, s.binding.podUID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) probe(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.target.JoinPath("/api/info").String(), nil)
	if err != nil {
		return ""
	}
	req.SetBasicAuth("opencode", s.password)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.process == nil {
		return ""
	}
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		return ""
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	return s.process.generation
}

var errGeneration = errors.New("worker generation is not ready or no longer current")

type generationTransport struct{ server *Server }

func (t generationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s := t.server
	// Hold the generation through dialing and response headers. The local port
	// cannot pass an old request to a replacement while the socket is opened.
	s.mu.RLock()
	defer s.mu.RUnlock()
	process := s.process
	if process == nil || !process.ready || r.Context().Value(generationKey{}) != process.generation {
		return nil, errGeneration
	}
	return s.transport.RoundTrip(r)
}

type generationKey struct{}
var ptyTerminalPath = regexp.MustCompile(`^/api/(?:pty|experimental/persistent-pty)/[A-Za-z0-9_-]+/connect(?:-token)?$`)

func isPTYTerminalRoute(r *http.Request) bool {
	return r != nil && (r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/connect") && ptyTerminalPath.MatchString(r.URL.Path) ||
		r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/connect-token") && ptyTerminalPath.MatchString(r.URL.Path))
}

func validTrustedHost(host string) bool {
	if host == "" { return false }
	parsed, err := url.Parse("https://" + host)
	return err == nil && parsed.Host == host && parsed.User == nil && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}
