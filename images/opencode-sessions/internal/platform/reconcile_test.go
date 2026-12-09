package platform

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestReconcileReclaimsLastDeletedSessionAndResumesExpiry(t *testing.T) {
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("session_cleanup_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") }()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := session.New(db)
	if err = store.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	root, err := store.Admit(ctx, "source", "immediate-delete")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.BindWorktree(ctx, root.ID, "/work/"+root.ID, "/data/worktrees/"+root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `INSERT INTO sessions(id,root_id,state) VALUES('platform-delete-session',$1,'ready')`, root.ID); err != nil {
		t.Fatal(err)
	}
	op, err := store.RequestSessionDelete(ctx, root.ID, "platform-delete-session", "/api/session/platform-delete-session")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimOperation(ctx, op.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.ObserveOperation(ctx, claimed, 204, nil, ""); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"not found","reason":"NotFound","code":404}`))
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	reconciler := NewReconciler(store, NewBridge(client, store, "workers", "pool", "", time.Minute))
	reconciler.reconcileRoot(ctx, root.ID)
	current, err := store.Root(ctx, root.ID)
	if err != nil || current.State != "expired" {
		t.Fatalf("confirmed last DELETE did not complete worker teardown: state=%q err=%v", current.State, err)
	}
	receipt, err := store.SessionDeleteOperation(ctx, root.ID, "platform-delete-session")
	if err != nil || receipt.ID != op.ID {
		t.Fatalf("teardown did not preserve delete receipt: %+v err=%v", receipt, err)
	}

	// A coordinator restart sees the durable expiring fence and safely finishes it.
	restarted, err := store.Admit(ctx, "source", "interrupted-expiry")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `UPDATE roots SET state='expiring' WHERE id=$1`, restarted.ID); err != nil {
		t.Fatal(err)
	}
	reconciler.reconcileRoot(ctx, restarted.ID)
	current, err = store.Root(ctx, restarted.ID)
	if err != nil || current.State != "expired" {
		t.Fatalf("interrupted teardown did not resume: state=%q err=%v", current.State, err)
	}
}

func TestReconcileSlowRootDoesNotBlockAdmissionAndIsSingleFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Reconciler{interval: 10 * time.Millisecond, nudges: make(chan string, 32)}
	oldRoot := "slow-existing-root"
	newRoot := "newly-admitted-root"
	var discoveries atomic.Int32
	repeatedScans := make(chan struct{})
	startedSlow := make(chan struct{})
	workerCanceled := make(chan struct{})
	startedNew := make(chan struct{})
	var activeSlow atomic.Int32
	var workerCancelOnce sync.Once
	var slowCalls atomic.Int32
	var slowStart sync.Once
	done := make(chan error, 1)
	go func() {
		done <- r.run(ctx, func(context.Context) ([]session.Root, error) {
			if discoveries.Add(1) == 3 {
				close(repeatedScans)
			}
			return []session.Root{{ID: oldRoot, ClaimUID: "claimed"}}, nil
		}, func(ctx context.Context, rootID string) bool {
			if rootID == newRoot {
				if _, ok := ctx.Deadline(); !ok {
					t.Errorf("provision context has no deadline")
				}
				close(startedNew)
			}
			return true
		}, func(ctx context.Context, rootID string) {
			if rootID != oldRoot {
				return
			}
			slowCalls.Add(1)
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("reconcile context has no deadline")
			}
			if activeSlow.Add(1) != 1 {
				t.Errorf("same-root reconciliation overlapped")
			}
			slowStart.Do(func() { close(startedSlow) })
			select {
			case <-ctx.Done():
				workerCancelOnce.Do(func() { close(workerCanceled) })
			case <-time.After(time.Second):
				t.Errorf("in-flight reconcile context was not canceled")
			}
			activeSlow.Add(-1)
		})
	}()

	select {
	case <-startedSlow:
	case <-time.After(time.Second):
		t.Fatal("slow root did not start")
	}
	// Repeated nudges for the in-flight root must not start another attempt.
	r.Nudge(oldRoot)
	r.Nudge(oldRoot)
	// This admission must dispatch in the independent startup lane while the
	// existing root remains blocked in maintenance.
	r.Nudge(newRoot)
	select {
	case <-startedNew:
	case <-time.After(time.Second):
		t.Fatal("newly admitted root was blocked by the slow root")
	}
	select {
	case <-repeatedScans:
	case <-time.After(time.Second):
		t.Fatal("reconciliation discovery did not revisit the in-flight root")
	}
	if got := slowCalls.Load(); got != 1 {
		t.Fatalf("same-root reconcile calls = %d, want 1 while first is in flight", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	select {
	case <-workerCanceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight worker did not observe cancellation")
	}
}
