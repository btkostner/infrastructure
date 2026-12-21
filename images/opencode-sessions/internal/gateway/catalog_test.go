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

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/projectcatalog"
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

const (
	catalogRootID    = "0123456789abcdef0123456789abcdef"
	catalogDirectory = "/data/worktrees/" + catalogRootID + "/" + catalogRootID
	catalogSource    = "https://example.invalid/source.git"
	catalogProjectID = "worker-project-id"
)

func testCatalogPublication(id string) session.CatalogPublication {
	return session.CatalogPublication{
		SessionID: id, Token: "owned-token", RootID: catalogRootID, Source: catalogSource,
		Projection: json.RawMessage(`{"data":{"id":"` + id + `","projectID":"` + catalogProjectID + `","location":{"directory":"` + catalogDirectory + `"}}}`),
	}
}

func newTestCatalogHandler(t *testing.T, fixture *primaryCatalogFixture) *Handler {
	t.Helper()
	primary := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(primary.Close)
	return New(nil, nil, Config{FrontURL: primary.URL, ProjectCatalogURL: primary.URL, FrontPassword: "secret", PilotURL: "https://pilot.example"})
}

type primaryCatalogFixture struct {
	sessions                                 map[string]catalogSession
	posts, patches, deletes                  int
	failPost, rejectPost, loseDeleteResponse bool
	children                                 []json.RawMessage
	ensures, locations                       int
	helperStatus                             int
	locationDirectory, locationProjectID     string
	onLocation                               func()
}

func (f *primaryCatalogFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == projectcatalog.Path {
		var input projectcatalog.EnsureRequest
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != basic(projectcatalog.Username, "secret") ||
			r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&input) != nil ||
			input != (projectcatalog.EnsureRequest{RootID: catalogRootID, Directory: catalogDirectory, Source: catalogSource}) {
			http.Error(w, "incorrect project metadata request", http.StatusBadRequest)
			return
		}
		f.ensures++
		status := f.helperStatus
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	if r.Header.Get("Authorization") != basic("opencode", "secret") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/location" {
		f.locations++
		if f.ensures == 0 || r.URL.Query().Get("location[directory]") != catalogDirectory || r.URL.Query().Has("directory") {
			http.Error(w, "incorrect native project location request", http.StatusBadRequest)
			return
		}
		directory, id := f.locationDirectory, f.locationProjectID
		if directory == "" {
			directory = catalogDirectory
		}
		if id == "" {
			id = catalogProjectID
		}
		if f.onLocation != nil {
			f.onLocation()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"directory": directory, "project": map[string]string{"id": id}})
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
		if f.locations == 0 {
			http.Error(w, "project not resolved before native registration", http.StatusConflict)
			return
		}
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
		value := catalogSession{ID: input.ID, ProjectID: catalogProjectID, ParentID: input.ParentID, Title: input.Title, Location: input.Location, Metadata: input.Metadata}
		f.sessions[input.ID] = value
		if f.failPost {
			http.Error(w, "lost response", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": value})
	case http.MethodPatch:
		f.patches++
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
	h := newTestCatalogHandler(t, fixture)
	title := "worker title"
	const token = "durable-random-ownership-token"
	publication := testCatalogPublication("ses_owned")
	publication.Token = token
	publication.Projection = json.RawMessage(`{"data":{"id":"ses_owned","projectID":"` + catalogProjectID + `","title":"worker title","parentID":"","location":{"directory":"` + catalogDirectory + `"},"metadata":{"client":"kept"},"time":{"archived":null}}}`)
	if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
		t.Fatal(err)
	}
	stored := fixture.sessions["ses_owned"]
	if fixture.posts != 1 || stored.ID != publication.SessionID || stored.ProjectID != catalogProjectID || stored.Location.Directory != catalogDirectory || stored.Title == nil || *stored.Title != title || !stored.hasOwner(token) {
		t.Fatalf("primary registration = %+v, posts=%d", stored, fixture.posts)
	}
	if _, ok := stored.Metadata["client"]; !ok {
		t.Fatalf("worker metadata was not preserved: %+v", stored.Metadata)
	}
}

func TestPrimaryCatalogRetriesFailedCreateAndAmbiguousDelete(t *testing.T) {
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{}, rejectPost: true, children: []json.RawMessage{}}
	h := newTestCatalogHandler(t, fixture)
	publication := testCatalogPublication("ses_retry")
	if err := h.applyPrimaryCatalog(context.Background(), publication); err == nil {
		t.Fatal("uncommitted primary create failure was acknowledged")
	}
	if _, ok := fixture.sessions[publication.SessionID]; ok {
		t.Fatal("failed primary create unexpectedly persisted a session")
	}
	fixture.rejectPost = false
	fixture.sessions[publication.SessionID] = catalogSession{ID: publication.SessionID, Location: struct {
		Directory string `json:"directory"`
	}{Directory: catalogDirectory}, Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"owned-token"`)}}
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

func TestPrimaryCatalogRetriesProjectPreparationBeforeCreate(t *testing.T) {
	tests := []struct {
		name, directory, projectID string
		helperStatus, locations    int
	}{
		{name: "helper failure", helperStatus: http.StatusServiceUnavailable},
		{name: "helper unexpected success status", helperStatus: http.StatusOK},
		{name: "wrong directory", directory: catalogDirectory + "/elsewhere", locations: 1},
		{name: "wrong project", projectID: "wrong-project", locations: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := &primaryCatalogFixture{
				sessions: map[string]catalogSession{}, helperStatus: tt.helperStatus,
				locationDirectory: tt.directory, locationProjectID: tt.projectID,
			}
			h := newTestCatalogHandler(t, fixture)
			publication := testCatalogPublication("ses_retry_project")
			if err := h.applyPrimaryCatalog(context.Background(), publication); err == nil {
				t.Fatal("primary catalog accepted failed project preparation")
			}
			if fixture.ensures != 1 || fixture.locations != tt.locations || fixture.posts != 0 {
				t.Fatalf("failed project preparation called helper=%d location=%d create=%d", fixture.ensures, fixture.locations, fixture.posts)
			}
			fixture.helperStatus, fixture.locationDirectory, fixture.locationProjectID = 0, "", ""
			if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
				t.Fatalf("repair did not publish after project preparation recovered: %v", err)
			}
			stored := fixture.sessions[publication.SessionID]
			if fixture.posts != 1 || stored.ProjectID != catalogProjectID || !stored.hasOwner(publication.Token) {
				t.Fatalf("repair created %d sessions with stored value %+v", fixture.posts, stored)
			}
		})
	}
}

func TestPrimaryCatalogRequiresWorkerProjectAndCanonicalDirectory(t *testing.T) {
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{}}
	h := newTestCatalogHandler(t, fixture)
	publication := testCatalogPublication("ses_invalid_project")
	projection := publication.Projection
	for _, invalid := range []string{
		strings.Replace(string(projection), catalogProjectID, "", 1),
		strings.Replace(string(projection), catalogDirectory, catalogDirectory+"/../"+catalogRootID, 1),
	} {
		publication.Projection = json.RawMessage(invalid)
		if err := h.applyPrimaryCatalog(context.Background(), publication); err == nil {
			t.Fatalf("primary catalog accepted invalid worker projection %s", invalid)
		}
	}
	if fixture.ensures != 0 || fixture.locations != 0 || fixture.posts != 0 {
		t.Fatalf("invalid worker projection called helper=%d location=%d create=%d", fixture.ensures, fixture.locations, fixture.posts)
	}
}

func TestPrimaryCatalogRechecksAdoptedSessionIdentity(t *testing.T) {
	const parentID = "ses_existing_parent"
	publication := testCatalogPublication("ses_existing_child")
	publication.ParentID = parentID
	publication.Projection = json.RawMessage(`{"data":{"id":"ses_existing_child","parentID":"` + parentID + `","projectID":"` + catalogProjectID + `","location":{"directory":"` + catalogDirectory + `"}}}`)
	existing := catalogSession{ID: publication.SessionID, ParentID: parentID, ProjectID: "legacy-directory-project", Metadata: map[string]json.RawMessage{
		catalogOwnerKey: json.RawMessage(`"owned-token"`),
	}}
	existing.Location.Directory = catalogDirectory
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{existing.ID: existing}}
	parent := catalogSession{ID: parentID, ProjectID: catalogProjectID, Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"parent-token"`)}}
	parent.Location.Directory = catalogDirectory
	fixture.sessions[parentID] = parent
	publication.ParentOwnershipToken = "parent-token"
	h := newTestCatalogHandler(t, fixture)
	if err := h.applyPrimaryCatalog(context.Background(), publication); err == nil {
		t.Fatal("matching location without session adoption was acknowledged")
	}
	fixture.onLocation = func() {
		replaced := existing
		replaced.ProjectID = catalogProjectID
		replaced.Metadata = map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"replaced-token"`)}
		fixture.sessions[existing.ID] = replaced
	}
	if err := h.applyPrimaryCatalog(context.Background(), publication); !errors.Is(err, errPrimarySessionConflict) {
		t.Fatalf("adoption with replaced ownership returned %v", err)
	}
	fixture.sessions[existing.ID] = existing
	fixture.onLocation = func() {
		adopted := existing
		adopted.ProjectID = catalogProjectID
		fixture.sessions[existing.ID] = adopted
	}
	if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
		t.Fatalf("adoption of a matching owned row failed: %v", err)
	}
	stored := fixture.sessions[existing.ID]
	if fixture.posts != 0 || fixture.patches != 0 || stored.ID != existing.ID || stored.ParentID != parentID || stored.Location.Directory != catalogDirectory || !stored.hasOwner(publication.Token) {
		t.Fatalf("project repair unexpectedly rewrote a session: posts=%d patches=%d stored=%+v", fixture.posts, fixture.patches, stored)
	}
}

func TestPrimaryCatalogNeverClaimsOrDeletesForeignIDs(t *testing.T) {
	foreign := catalogSession{ID: "ses_foreign", Location: struct {
		Directory string `json:"directory"`
	}{Directory: "/primary"}, Metadata: map[string]json.RawMessage{catalogOwnerKey: json.RawMessage(`"another-token"`)}}
	fixture := &primaryCatalogFixture{sessions: map[string]catalogSession{"ses_foreign": foreign}}
	h := newTestCatalogHandler(t, fixture)
	publication := testCatalogPublication(foreign.ID)
	if err := h.applyPrimaryCatalog(context.Background(), publication); !errors.Is(err, errPrimarySessionConflict) {
		t.Fatalf("foreign live row publication error = %v", err)
	}
	publication.Deleted = true
	if err := h.applyPrimaryCatalog(context.Background(), publication); err != nil {
		t.Fatalf("foreign row tombstone error = %v", err)
	}
	if fixture.deletes != 0 || fixture.posts != 0 || fixture.ensures != 0 {
		t.Fatalf("foreign row publication triggered deletes=%d posts=%d project preparations=%d", fixture.deletes, fixture.posts, fixture.ensures)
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
