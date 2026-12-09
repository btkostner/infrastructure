package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Init struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	ProjectID string `json:"projectID"`
	Password  string `json:"password"`
}
type Server struct {
	mu      sync.Mutex
	current Init
	cmd     *exec.Cmd
	port    string
}

func New() *Server {
	return &Server{port: "4096", current: Init{ID: os.Getenv("OPENCODE_WORKER_ID"), Password: os.Getenv("OPENCODE_PASSWORD")}}
}
func (s *Server) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("POST /init", http.HandlerFunc(s.authenticate(s.initialize)))
	mux.Handle("GET /native/{tail...}", http.HandlerFunc(s.authenticate(s.proxy)))
	mux.Handle("POST /native/{tail...}", http.HandlerFunc(s.authenticate(s.proxy)))
	mux.Handle("PUT /native/{tail...}", http.HandlerFunc(s.authenticate(s.proxy)))
	mux.Handle("PATCH /native/{tail...}", http.HandlerFunc(s.authenticate(s.proxy)))
	mux.Handle("DELETE /native/{tail...}", http.HandlerFunc(s.authenticate(s.proxy)))
	srv := &http.Server{Addr: ":4097", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
		s.stop()
	}()
	return srv.ListenAndServe()
}
func (s *Server) authenticate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		password := s.current.Password
		s.mu.Unlock()
		user, got, ok := r.BasicAuth()
		if !ok || user != "opencode-coordinator" || password == "" || got != password {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
func (s *Server) initialize(w http.ResponseWriter, r *http.Request) {
	var in Init
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.ID == "" || in.Source == "" || in.ProjectID == "" || in.Password == "" {
		http.Error(w, "invalid initialization", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil {
		if s.current.ID == in.ID {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "worker incarnation already initialized", http.StatusConflict)
		return
	}
	if s.current.ID != "" && s.current.ID != in.ID {
		http.Error(w, "worker incarnation mismatch", http.StatusConflict)
		return
	}
	s.current = in
	root := "/data/source"
	if err := os.MkdirAll(root, 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cmd := exec.CommandContext(r.Context(), "git", "clone", "--", in.Source, root)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		http.Error(w, fmt.Sprintf("git clone: %v: %s", err, strings.TrimSpace(string(output))), http.StatusBadGateway)
		return
	}
	if err := os.MkdirAll("/data/worktrees", 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.cmd = exec.Command("/usr/local/bin/opencode", "serve", "--hostname", "127.0.0.1", "--port", s.port)
	s.cmd.Dir = root
	s.cmd.Env = append(os.Environ(), "OPENCODE_PASSWORD="+in.Password, "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1")
	if err := s.cmd.Start(); err != nil {
		s.cmd = nil
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	go func(cmd *exec.Cmd) { _ = cmd.Wait() }(s.cmd)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://127.0.0.1:"+s.port+"/api/info", nil)
		if err != nil {
			break
		}
		req.SetBasicAuth("opencode", in.Password)
		response, err := http.DefaultClient.Do(req)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	http.Error(w, "native server failed readiness", http.StatusGatewayTimeout)
}
func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	password := s.current.Password
	s.mu.Unlock()
	target := "http://127.0.0.1:" + s.port + strings.TrimPrefix(r.URL.Path, "/native")
	req, e := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	req.Header = r.Header.Clone()
	req.Header.Del("Authorization")
	req.SetBasicAuth("opencode", password)
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		http.Error(w, e.Error(), 502)
		return
	}
	defer resp.Body.Close()
	for k, values := range resp.Header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
func (s *Server) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	s.cmd = nil
	s.current = Init{}
}
func Canonical(path string) string { p, _ := filepath.Abs(path); return p }
