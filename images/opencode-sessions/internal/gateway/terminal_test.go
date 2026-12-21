package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openWorkerRouteStore(t *testing.T, schema string) (*pgxpool.Pool, *session.Store) {
	t.Helper()
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`) })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	store := session.New(db)
	if err := store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	return db, store
}

func TestStockTerminalOwnershipFromCreateAndList(t *testing.T) {
	db, store := openWorkerRouteStore(t, "gateway_stock_terminal_test")
	ctx := t.Context()
	if _, err := db.Exec(ctx, `INSERT INTO roots(id,source,project,directory,state,phase,generation)
		VALUES ('root-terminal','https://example.invalid/source','project','/worker','active','prepared','generation-1')`); err != nil {
		t.Fatal(err)
	}

	h := New(store, nil, Config{})
	const endpoint = "/api/experimental/session/ses_test/terminal"
	if err := h.rememberCreatedResource(ctx, "root-terminal", "generation-1", endpoint, []byte(`{"data":{"id":"pty_new"}}`)); err != nil {
		t.Fatal(err)
	}
	const listed = `{"data":[{"id":"pty_existing"}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != endpoint || r.Method != http.MethodGet {
			t.Errorf("unexpected worker request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(listed))
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, endpoint, nil).WithContext(ctx)
	req.Header.Set("Accept-Encoding", "gzip")
	h.proxyTo(rec, req, target, "root-terminal", "generation-1")
	if rec.Code != http.StatusOK || rec.Body.String() != listed {
		t.Fatalf("terminal list = %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"pty_new", "pty_existing"} {
		owner, generation, err := store.ResolveResource(ctx, "persistent-pty", id)
		if err != nil || owner.ID != "root-terminal" || generation != "generation-1" {
			t.Errorf("terminal %s owner = %q/%q, err=%v", id, owner.ID, generation, err)
		}
	}
}

func TestDeleteQueuedSessionWithoutWorkerOrPrimary(t *testing.T) {
	_, store := openWorkerRouteStore(t, "gateway_queued_session_delete_test")
	ctx := t.Context()
	const id = "ses_queued"
	if err := store.AdmitSessionCreate(ctx, "https://example.invalid/source", "/workspace/project", id, []byte(`{"id":"ses_queued"}`)); err != nil {
		t.Fatal(err)
	}
	h := New(store, nil, Config{FrontPassword: "secret"})
	request := func(method string) int {
		t.Helper()
		req := httptest.NewRequest(method, "/api/session/"+id, nil).WithContext(ctx)
		req.Header.Set("Authorization", basic("opencode", "secret"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := request(http.MethodDelete); got != http.StatusNoContent {
		t.Fatalf("delete before worker startup returned %d", got)
	}
	if got := request(http.MethodDelete); got != http.StatusNoContent {
		t.Fatalf("repeated delete returned %d", got)
	}
	if got := request(http.MethodGet); got != http.StatusGone {
		t.Fatalf("deleted session read returned %d", got)
	}
}
