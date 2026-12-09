package session

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"

	"github.com/btkostner/infrastructure/images/opencode-sessions/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("OPENCODE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OPENCODE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	s := New(db)
	if err = s.Migrate(ctx, `DROP TABLE IF EXISTS resources,leases,operations,root_heads,sessions,roots CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	return s
}
func prepareTestRoot(t *testing.T, s *Store, root Root) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.db.Exec(ctx, `UPDATE roots SET phase='prepared',directory=$2,native_root=$3 WHERE id=$1`, root.ID, "/work/"+root.ID, "/data/worktrees/"+root.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CompletePrepare(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentAdmissionCreatesDistinctDurableReservations(t *testing.T) {
	s := testStore(t)
	const n = 16
	roots := make(chan Root, n)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			root, err := s.Admit(context.Background(), "https://example.invalid/source", "project")
			roots <- root
			errs <- err
		}()
	}
	wg.Wait()
	close(roots)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for root := range roots {
		if root.ID == "" || seen[root.ID] {
			t.Fatalf("duplicate or empty reservation %q", root.ID)
		}
		seen[root.ID] = true
	}
	if len(seen) != n {
		t.Fatalf("created %d reservations, want %d", len(seen), n)
	}
}

func TestUncertainCreateKeepsDurableDemand(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(ctx, `SELECT id,root_id,kind,subject,payload,state,attempt,generation,lease_until FROM operations WHERE root_id=$1`, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("admission did not persist bootstrap demand")
	}
	var op Operation
	if err = rows.Scan(&op.ID, &op.RootID, &op.Kind, &op.Subject, &op.Payload, &op.State, &op.Attempt, &op.Generation, &op.LeaseUntil); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkUncertain(ctx, op); err != nil {
		t.Fatal(err)
	}
	active, err := s.Demand(ctx, root.ID)
	if err != nil || !active {
		t.Fatalf("uncertain create demand = %t, %v", active, err)
	}
}

func TestRootHeadAllowsOnlyOneFirstSessionAndSameIDRetry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	payload := json.RawMessage(`{"id":"ses_first","location":{"directory":"/work/root"}}`)
	op, state, err := s.ReserveSessionCreate(ctx, root.ID, "ses_first", "", payload)
	if err != nil || state != "creating" {
		t.Fatalf("first admission: op=%q state=%q err=%v", op, state, err)
	}
	retry, retryState, err := s.ReserveSessionCreate(ctx, root.ID, "ses_first", "", payload)
	if err != nil || retry != op || retryState != "creating" {
		t.Fatalf("same-ID retry: op=%q state=%q err=%v", retry, retryState, err)
	}
	if _, _, err = s.ReserveSessionCreate(ctx, root.ID, "ses_second", "", json.RawMessage(`{"id":"ses_second"}`)); err == nil {
		t.Fatal("second first-root session was admitted")
	}
}

func TestLateDeleteFencesCreateBinding(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	payload := json.RawMessage(`{"id":"ses_race","location":{"directory":"/work/root"}}`)
	if _, _, err = s.ReserveSessionCreate(ctx, root.ID, "ses_race", "", payload); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	retireResult := make(chan error, 1)
	bindResult := make(chan error, 1)
	go func() {
		<-start
		retireResult <- s.RetireSession(ctx, root.ID, "ses_race")
	}()
	go func() {
		<-start
		bindResult <- s.Bind(ctx, root.ID, "ses_race", "", "/work/root", json.RawMessage(`{"id":"ses_race"}`))
	}()
	close(start)
	if err = <-retireResult; err != nil {
		t.Fatal(err)
	}
	_ = <-bindResult // It may commit before DELETE, but can never undo the subsequent retirement.
	retired, err := s.SessionRetired(ctx, root.ID, "ses_race")
	if err != nil || !retired {
		t.Fatalf("retired marker = %t, %v", retired, err)
	}
	if _, err = s.ResolveSession(ctx, "ses_race"); err == nil {
		t.Fatal("deleted session remained routable")
	}
}

func TestAdmissionRacesExpiryWithoutCrossingTheFence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET phase='prepared',directory='/workspace/root',native_root='/data/worktrees/root',idle_since=clock_timestamp()-interval '169 hours' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePrepare(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp()-interval '169 hours' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	enqueue := make(chan error, 1)
	expiry := make(chan error, 1)
	go func() { <-start; _, e := s.Enqueue(ctx, root.ID, "prompt", "new-request", []byte("{}")); enqueue <- e }()
	go func() { <-start; _, _, e := s.BeginExpiry(ctx, root.ID); expiry <- e }()
	close(start)
	enqueueErr := <-enqueue
	if err = <-expiry; err != nil {
		t.Fatal(err)
	}
	current, err := s.Root(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if enqueueErr == nil && current.State != "active" {
		t.Fatalf("accepted work after expiry fence: state=%s", current.State)
	}
	if current.State == "expiring" {
		var pending bool
		if err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain'))`, root.ID).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending {
			t.Fatal("expiry fenced a root with pending work")
		}
	}
}
