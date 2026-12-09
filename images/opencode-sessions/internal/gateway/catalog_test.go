package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSessionCollectionListsUseNativePrimary(t *testing.T) {
	const base = "?limit=500&order=desc&parentID=null"
	const directory = "/data/worktrees/root/root"
	for _, filter := range []string{"", "&directory=" + directory, "&location%5Bdirectory%5D=" + directory} {
		t.Run(filter, func(t *testing.T) {
			called := false
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.URL.Path != "/api/session" || r.Method != http.MethodGet {
					t.Errorf("primary request = %s %s", r.Method, r.URL.RequestURI())
				}
				if got := r.Header.Get("Authorization"); got != basic("opencode", "secret") {
					t.Errorf("primary authorization = %q", got)
				}
				q := r.URL.Query()
				if q.Get("limit") != "500" || q.Get("order") != "desc" || q.Get("parentID") != "null" {
					t.Errorf("native list filters = %s", r.URL.RawQuery)
				}
				want := ""
				if filter != "" {
					want = directory
				}
				if q.Get("directory") != want || q.Has("location[directory]") {
					t.Errorf("native list directory = %s, want %q", r.URL.RawQuery, want)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"ses_owned","location":{"directory":"/data/worktrees/root/root"}}],"cursor":{}}`))
			}))
			defer primary.Close()
			h := New(nil, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
			r := httptest.NewRequest(http.MethodGet, "/api/session"+base+filter, nil)
			r.Header.Set("Authorization", basic("opencode", "secret"))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK || !called || !strings.Contains(w.Body.String(), "ses_owned") {
				t.Fatalf("native session list = %d %s; called=%v", w.Code, w.Body, called)
			}
		})
	}
}

func TestUnmappedSessionDetailUsesNativePrimary(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	const schema = "gateway_native_session_test"
	if _, err = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		admin.Close()
	})
	store := session.New(db)
	if err := store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	called := false
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Method != http.MethodGet || r.URL.Path != "/api/session/ses_legacy" {
			t.Errorf("primary session detail request = %s %s", r.Method, r.URL.RequestURI())
		}
		_, _ = w.Write([]byte(`{"data":{"id":"ses_legacy","location":{"directory":"/legacy"}}}`))
	}))
	defer primary.Close()
	h := New(store, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
	r := httptest.NewRequest(http.MethodGet, "/api/session/ses_legacy?location%5Bdirectory%5D=%2Flegacy", nil)
	r.Header.Set("Authorization", basic("opencode", "secret"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !called || !strings.Contains(w.Body.String(), "ses_legacy") {
		t.Fatalf("native legacy session detail = %d %s; called=%v", w.Code, w.Body, called)
	}
}

type primaryCatalogFixture struct {
	sessions                                 map[string]catalogSession
	posts, deletes                           int
	failPost, rejectPost, loseDeleteResponse bool
	children                                 []json.RawMessage
}

func (f *primaryCatalogFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != basic("opencode", "secret") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/session" {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.children, "cursor": map[string]any{}})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/session/")
	id, _ = url.PathUnescape(id)
	switch r.Method {
	case http.MethodGet:
		value, ok := f.sessions[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": value})
	case http.MethodPost:
		f.posts++
		var input struct {
			ID       string  `json:"id"`
			ParentID string  `json:"parentID"`
			Title    *string `json:"title"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
			Metadata map[string]json.RawMessage `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if f.rejectPost {
			http.Error(w, "primary unavailable", http.StatusBadGateway)
			return
		}
		value := catalogSession{ID: input.ID, ParentID: input.ParentID, Title: input.Title, Location: input.Location, Metadata: input.Metadata}
		f.sessions[input.ID] = value
		if f.failPost {
			http.Error(w, "lost response", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": value})
	case http.MethodPatch:
		var patch struct {
			Title    *string                    `json:"title"`
			Archived *bool                      `json:"archived"`
			Metadata map[string]json.RawMessage `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		value, ok := f.sessions[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if patch.Title != nil {
			value.Title = patch.Title
		}
		if patch.Archived != nil {
			if *patch.Archived {
				value.Time.Archived = json.RawMessage(`"2026-12-09T00:00:00Z"`)
			} else {
				value.Time.Archived = nil
			}
		}
		if patch.Metadata != nil {
			value.Metadata = patch.Metadata
		}
		f.sessions[id] = value
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		f.deletes++
		delete(f.sessions, id)
		if f.loseDeleteResponse {
			http.Error(w, "lost response", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", 405)
	}
}

func TestPrimaryCatalogReconcilesLostCreateResponseByOwnershipToken(t *testing.T) {
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{}, failPost: true}
	primary := httptest.NewServer(http.HandlerFunc(fixture.serve))
	defer primary.Close()
	h := New(nil, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
	title := "worker title"
	const token = "durable-random-ownership-token"
	projection := json.RawMessage(`{"data":{"id":"ses_owned","title":"worker title","parentID":"","location":{"directory":"/data/worktrees/root/root"},"metadata":{"client":"kept"},"time":{"archived":null}}}`)
	publication := session.CatalogPublication{SessionID: "ses_owned", Token: token, Projection: projection}
	if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
		t.Fatal(err)
	}
	stored := fixture.sessions["ses_owned"]
	if fixture.posts != 1 || stored.ID != publication.SessionID || stored.Location.Directory != "/data/worktrees/root/root" || stored.Title == nil || *stored.Title != title || !stored.hasOwner(token) {
		t.Fatalf("primary registration = %+v, posts=%d", stored, fixture.posts)
	}
	if _, ok := stored.Metadata["client"]; !ok {
		t.Fatalf("worker metadata was not preserved: %+v", stored.Metadata)
	}
}

func TestPrimaryCatalogRetriesFailedCreateAndAmbiguousDelete(t *testing.T) {
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{}, rejectPost: true, children: []json.RawMessage{}}
	primary := httptest.NewServer(http.HandlerFunc(fixture.serve))
	defer primary.Close()
	h := New(nil, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
	publication := session.CatalogPublication{SessionID: "ses_retry", Token: "owned-token", Projection: json.RawMessage(`{"data":{"id":"ses_retry","location":{"directory":"/data/worktrees/root/root"}}}`)}
	if err := h.applyPrimaryCatalog(context.Background(), publication); err == nil {
		t.Fatal("uncommitted primary create failure was acknowledged")
	}
	if _, ok := fixture.sessions[publication.SessionID]; ok {
		t.Fatal("failed primary create unexpectedly persisted a session")
	}
	fixture.rejectPost = false
	fixture.sessions[publication.SessionID] = catalogSession{ID: publication.SessionID, Location: struct {
		Directory string `json:"directory"`
	}{Directory: "/data/worktrees/root/root"}, Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"owned-token"`)}}
	fixture.loseDeleteResponse = true
	if err := h.applyPrimaryCatalog(context.Background(), session.CatalogPublication{SessionID: publication.SessionID, Token: "owned-token", Deleted: true}); err == nil {
		t.Fatal("lost primary delete response was acknowledged")
	}
	fixture.loseDeleteResponse = false
	if err := h.applyPrimaryCatalog(context.Background(), session.CatalogPublication{SessionID: publication.SessionID, Token: "owned-token", Deleted: true}); err != nil {
		t.Fatalf("ambiguous delete retry = %v", err)
	}
	if fixture.deletes != 1 {
		t.Fatalf("primary DELETE attempts = %d", fixture.deletes)
	}
}

func TestPrimaryCatalogNeverClaimsOrDeletesForeignIDs(t *testing.T) {
	foreign := catalogSession{ID: "ses_foreign", Location: struct {
		Directory string `json:"directory"`
	}{Directory: "/primary"}, Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"another-token"`)}}
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{"ses_foreign": foreign}}
	primary := httptest.NewServer(http.HandlerFunc(fixture.serve))
	defer primary.Close()
	h := New(nil, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
	publication := session.CatalogPublication{SessionID: foreign.ID, Token: "owned-token", Projection: json.RawMessage(`{"data":{"id":"ses_foreign","location":{"directory":"/primary"}}}`)}
	if err := h.applyPrimaryCatalog(context.Background(), publication); !errors.Is(err, errPrimarySessionConflict) {
		t.Fatalf("foreign live row publication error = %v", err)
	}
	publication.Deleted = true
	if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
		t.Fatalf("foreign row tombstone error = %v", err)
	}
	if fixture.deletes != 0 || fixture.posts != 0 {
		t.Fatalf("foreign row was mutated: posts=%d deletes=%d", fixture.posts, fixture.deletes)
	}
}

func TestPrimaryCatalogDeleteWaitsForChildren(t *testing.T) {
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{}, children: []json.RawMessage{json.RawMessage(`{"id":"ses_foreign_child"}`)}}
	fixture.sessions["ses_owned"] = catalogSession{ID: "ses_owned", Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"owned-token"`)}}
	primary := httptest.NewServer(http.HandlerFunc(fixture.serve))
	defer primary.Close()
	h := New(nil, nil, Config{FrontURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
	err := h.applyPrimaryCatalog(context.Background(), session.CatalogPublication{SessionID: "ses_owned", Token: "owned-token", Deleted: true})
	if err == nil || fixture.deletes != 0 {
		t.Fatalf("parent deletion with a child: err=%v deletes=%d", err, fixture.deletes)
	}
}
