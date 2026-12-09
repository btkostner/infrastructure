package session

import (
	"context"
	"encoding/json"
	"errors"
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
	if err = s.Migrate(ctx, migrations.Initial); err != nil {
		t.Fatalf("reapplying schema migration: %v", err)
	}
	return s
}
func prepareTestRoot(t *testing.T, s *Store, root Root) {
	t.Helper()
	if err := s.BindWorktree(context.Background(), root.ID, "/work/"+root.ID, "/data/worktrees/"+root.ID); err != nil {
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
	if err != nil || retired {
		t.Fatalf("pending delete retired marker = %t, %v", retired, err)
	}
	if _, err = s.ResolveSession(ctx, "ses_race"); err != nil {
		t.Fatalf("pending delete hid session before native confirmation: %v", err)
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
	if err = s.BindWorktree(ctx, root.ID, "/workspace/root", "/data/worktrees/root"); err != nil {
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
func TestMutationReservationIsIdempotentAndFencesStaleActivity(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	version, err := s.ActivityVersion(ctx, root.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	m := Mutation{Key: "request-1", Kind: "prompt", NativeID: "ses_one", Method: "POST", Path: "/session/ses_one/prompt", ContentType: "application/json", Body: []byte(`{"message":"hello"}`)}
	first, err := s.EnqueueMutation(ctx, root.ID, m)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.EnqueueMutation(ctx, root.ID, m)
	if err != nil || retry.ID != first.ID {
		t.Fatalf("retry=%q want %q, err=%v", retry.ID, first.ID, err)
	}
	m.Body = []byte(`{"message":"different"}`)
	if _, err = s.EnqueueMutation(ctx, root.ID, m); !errors.Is(err, ErrMutationConflict) {
		t.Fatalf("conflicting retry error=%v", err)
	}
	if err = s.RecordActivity(ctx, root.ID, "", version, false); err == nil {
		t.Fatal("stale native activity sample crossed an accepted mutation")
	}
	ops, err := s.PendingOperations(ctx, root.ID)
	if err != nil || len(ops) != 1 || string(ops[0].Body) != `{"message":"hello"}` {
		t.Fatalf("pending durable payload=%+v, err=%v", ops, err)
	}
}
func TestHeaderlessModelMutationGetsDistinctDurableOperations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	m := Mutation{Kind: "mutation", Subject: "ses_model", Method: "POST", Path: "/api/session/ses_model/model", ContentType: "application/json", Body: []byte(`{"model":{"id":"big-pickle","providerID":"opencode"}}`)}
	first, err := s.EnqueueMutation(ctx, root.ID, m)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.EnqueueMutation(ctx, root.ID, m)
	if err != nil || retry.ID == first.ID {
		t.Fatalf("headerless model operations collapsed: first=%q retry=%q err=%v", first.ID, retry.ID, err)
	}
}

func TestPromptAdmissionWakesParkedRootAndStoresEmptyNativeResponse(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='parked',claim_uid='claim-1',sandbox_uid='sandbox-1' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	op, err := s.EnqueueMutation(ctx, root.ID, Mutation{Key: "msg_native", Kind: "prompt", Subject: "ses_one", NativeID: "msg_native", Method: "POST", Path: "/api/session/ses_one/prompt", ContentType: "application/json", Body: []byte(`{"id":"msg_native","text":"hello"}`)})
	if err != nil {
		t.Fatal(err)
	}
	conflict := Mutation{Key: "different-key", Kind: "prompt", Subject: "ses_one", NativeID: "msg_native", Method: "POST", Path: "/api/session/ses_one/prompt", ContentType: "application/json", Body: []byte(`{"id":"msg_native","text":"changed"}`)}
	if _, err = s.EnqueueMutation(ctx, root.ID, conflict); !errors.Is(err, ErrMutationConflict) {
		t.Fatalf("native message ID with changed prompt returned %v", err)
	}
	if err = s.Wake(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	root, err = s.Root(ctx, root.ID)
	if err != nil || root.State != "active" {
		t.Fatalf("prompt did not wake parked root: root=%+v err=%v", root, err)
	}
	if err = s.AdoptWorker(ctx, root, "sandbox-2", "generation-1"); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimOperation(ctx, op.ID, "generation-1")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AcceptOperation(ctx, claimed, 204, nil, ""); err != nil {
		t.Fatal(err)
	}
	saved, err := s.GetOperation(ctx, op.ID)
	if err != nil || saved.Status == nil || *saved.Status != 204 || saved.ResultContentType != "" || len(saved.Result) != 0 || saved.State != "accepted" {
		t.Fatalf("empty 204 was not stored faithfully: op=%+v err=%v", saved, err)
	}
	if err = s.SettleAcceptedPrompt(ctx, root.ID, "msg_native"); err != nil {
		t.Fatal(err)
	}
	busy, err := s.Demand(ctx, root.ID)
	if err != nil || busy {
		t.Fatalf("settled prompt retained durable demand: busy=%v err=%v", busy, err)
	}
	model := Mutation{Kind: "mutation", Subject: "ses_one", Method: "POST", Path: "/api/session/ses_one/model", ContentType: "application/json", Body: []byte(`{"model":{"id":"missing","providerID":"opencode"}}`)}
	modelOp, err := s.EnqueueMutation(ctx, root.ID, model)
	if err != nil {
		t.Fatal(err)
	}
	modelOp, err = s.ClaimOperation(ctx, modelOp.ID, "generation-1")
	if err != nil {
		t.Fatal(err)
	}
	response := []byte("invalid model")
	if err = s.ObserveOperation(ctx, modelOp, 400, response, "text/plain"); err != nil {
		t.Fatal(err)
	}
	saved, err = s.GetOperation(ctx, modelOp.ID)
	if err != nil || saved.State != "done" || saved.Status == nil || *saved.Status != 400 || saved.ResultContentType != "text/plain" || string(saved.Result) != string(response) {
		t.Fatalf("non-JSON native response was not stored faithfully: op=%+v err=%v", saved, err)
	}
}

func TestDeleteIntentRemainsRoutableUntilNativeConfirmation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	payload := json.RawMessage(`{"id":"ses_delete","location":{"directory":"/work/root"}}`)
	if _, _, err = s.ReserveSessionCreate(ctx, root.ID, "ses_delete", "", payload); err != nil {
		t.Fatal(err)
	}
	if err = s.Bind(ctx, root.ID, "ses_delete", "", "/work/"+root.ID, payload); err != nil {
		t.Fatal(err)
	}
	if err = s.CompleteCreate(ctx, root.ID, "ses_delete", 200); err != nil {
		t.Fatal(err)
	}
	op, err := s.RequestSessionDelete(ctx, root.ID, "ses_delete", "/api/session/ses_delete")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.RequestSessionDelete(ctx, root.ID, "ses_delete", "/api/session/ses_delete")
	if err != nil || retry.ID != op.ID {
		t.Fatalf("delete retry=%q want %q, err=%v", retry.ID, op.ID, err)
	}
	if _, err = s.ResolveSession(ctx, "ses_delete"); err != nil {
		t.Fatalf("pending delete was hidden before confirmation: %v", err)
	}
	claimed, err := s.ClaimOperation(ctx, op.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.MarkUncertain(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResolveSession(ctx, "ses_delete"); err != nil {
		t.Fatalf("uncertain delete was hidden before confirmation: %v", err)
	}
	if err = s.Observe(ctx, claimed, 404, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResolveSession(ctx, "ses_delete"); err == nil {
		t.Fatal("confirmed native deletion remained routable")
	}
}

func TestWorktreeAdmissionSeparatesHeaderlessRequestsAndReplaysExplicitKeys(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	request := WorktreeAdmission{
		Source: "https://example.invalid/source", Project: "project",
		From: "/workspace/project", Branch: "main",
	}
	stock, err := s.AdmitWorktree(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	stockRetry, err := s.AdmitWorktree(ctx, request)
	if err != nil || stockRetry.ID == stock.ID {
		t.Fatalf("headerless retry collapsed into %q: err=%v", stockRetry.ID, err)
	}
	keyed := request
	keyed.Key = "request-1"
	first, err := s.AdmitWorktree(ctx, keyed)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.AdmitWorktree(ctx, keyed)
	if err != nil || retry.ID != first.ID {
		t.Fatalf("explicit replay=%q want %q, err=%v", retry.ID, first.ID, err)
	}
	keyed.Branch = "release"
	if _, err = s.AdmitWorktree(ctx, keyed); !errors.Is(err, ErrMutationConflict) {
		t.Fatalf("explicit key with a different branch returned %v", err)
	}
	keyed = request
	keyed.Key = "request-2"
	keyed.From = "/another/path"
	if _, err = s.AdmitWorktree(ctx, keyed); err != nil {
		t.Fatalf("distinct path was not given its own reservation: %v", err)
	}
	keyed.Key = "request-1"
	if _, err = s.AdmitWorktree(ctx, keyed); !errors.Is(err, ErrMutationConflict) {
		t.Fatalf("explicit key with a different source path returned %v", err)
	}
	branch, err := s.WorktreeBranch(ctx, first.ID)
	if err != nil || branch != "main" {
		t.Fatalf("persisted branch=%q err=%v", branch, err)
	}
}

func TestAbandonedWorktreeReservationCanExpire(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.AdmitWorktree(ctx, WorktreeAdmission{
		Source: "https://example.invalid/source", Project: "project",
		From: "/workspace/project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET created_at=clock_timestamp()-interval '16 minutes' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	expiring, started, err := s.BeginExpiry(ctx, root.ID)
	if err != nil || !started || expiring.State != "expiring" {
		t.Fatalf("abandoned reservation expiry: root=%+v started=%t err=%v", expiring, started, err)
	}
}

func TestSuspendRequiresFreshNativeIdleEvidence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	version, err := s.ActivityVersion(ctx, root.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordActivity(ctx, root.ID, "", version, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp()-interval '3 minutes',observed_at=clock_timestamp()-interval '31 seconds' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.BeginSuspend(ctx, root.ID); err != nil || ok {
		t.Fatalf("stale observation suspended root: ok=%t err=%v", ok, err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET observed_at=clock_timestamp() WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.BeginSuspend(ctx, root.ID); err != nil || !ok {
		t.Fatalf("fresh idle observation failed to suspend: ok=%t err=%v", ok, err)
	}
}
