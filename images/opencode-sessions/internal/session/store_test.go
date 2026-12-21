package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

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
	if err = s.Migrate(ctx, `DROP TABLE IF EXISTS notification_registry,session_schema_migrations CASCADE; DROP TABLE IF EXISTS resources,leases,operations,root_heads,sessions,roots CASCADE`); err != nil {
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
func TestSessionDetailProjectionFindsOnlyReadyOwnedSessions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "ses_projection"
	const projection = `{"data":{"id":"ses_projection","title":"stored session"}}`
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state,projection) VALUES ($1,$2,'ready',$3)`, sessionID, root.ID, projection); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='parked' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.SessionDetailProjection(ctx, root.ID, sessionID)
	var detail struct {
		Data struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"data"`
	}
	if err != nil || json.Unmarshal(got, &detail) != nil || detail.Data.ID != sessionID || detail.Data.Title != "stored session" {
		t.Fatalf("parked session projection = %s, %v", got, err)
	}
	if got, err = s.SessionDetailProjection(ctx, "another-root", sessionID); err != nil || len(got) != 0 {
		t.Fatalf("foreign session projection = %s, %v", got, err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='expiring' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if got, err = s.SessionDetailProjection(ctx, root.ID, sessionID); err != nil || len(got) != 0 {
		t.Fatalf("expiring session projection = %s, %v", got, err)
	}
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
	retired, err := s.SessionRetired(ctx, root.ID, "ses_race")
	if err != nil {
		t.Fatal(err)
	}
	if bindErr := <-bindResult; bindErr == nil {
		if retired {
			t.Fatal("successful create binding was retired")
		}
		if _, err = s.ResolveSession(ctx, "ses_race"); err != nil {
			t.Fatalf("create that won the root fence was hidden: %v", err)
		}
	} else {
		if !retired {
			t.Fatalf("queued create cancellation did not retire its session: %v", bindErr)
		}
		if _, err = s.ResolveSession(ctx, "ses_race"); err == nil {
			t.Fatal("locally canceled session remained routable")
		}
		op, e := s.SessionDeleteOperation(ctx, root.ID, "ses_race")
		if e != nil || op.State != "done" || op.Status == nil || *op.Status != 204 {
			t.Fatalf("local cancellation receipt=%+v err=%v", op, e)
		}
	}
}

func TestAdmissionRacesExpiryWithoutCrossingTheFence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET phase='prepared',directory='/workspace/root',native_root='/data/worktrees/root' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.BindWorktree(ctx, root.ID, "/workspace/root", "/data/worktrees/root"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp()-interval '169 hours',observed_at=clock_timestamp() WHERE id=$1`, root.ID); err != nil {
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
func TestConfirmedDeleteReclaimsOnlyAfterLastSessionAndKeepsReceipt(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "delete-cleanup")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	for _, row := range []struct{ id, parent string }{
		{"delete-parent", ""},
		{"delete-child", "delete-parent"},
		{"surviving-session", ""},
	} {
		if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,parent_id,state) VALUES($1,$2,NULLIF($3,''),'ready')`, row.id, root.ID, row.parent); err != nil {
			t.Fatal(err)
		}
	}

	acknowledgeDelete := func(id string, status int) Operation {
		t.Helper()
		op, e := s.RequestSessionDelete(ctx, root.ID, id, "/api/session/"+id)
		if e != nil {
			t.Fatal(e)
		}
		claimed, e := s.ClaimOperation(ctx, op.ID, "")
		if e != nil {
			t.Fatal(e)
		}
		if e = s.ObserveOperation(ctx, claimed, status, []byte("{}"), "application/json"); e != nil {
			t.Fatal(e)
		}
		return op
	}
	parentDelete := acknowledgeDelete("delete-parent", 404)
	var intent bool
	if err = s.db.QueryRow(ctx, `SELECT delete_confirmed FROM roots WHERE id=$1`, root.ID).Scan(&intent); err != nil || !intent {
		t.Fatalf("durable delete intent = %t, %v", intent, err)
	}
	if op, e := s.SessionDeleteOperation(ctx, root.ID, "delete-parent"); e != nil || op.ID != parentDelete.ID || op.State != "done" {
		t.Fatalf("durable DELETE receipt = %+v, %v", op, e)
	}
	for _, id := range []string{"delete-parent", "delete-child"} {
		var state string
		if err = s.db.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1`, id).Scan(&state); err != nil || state != "deleted" {
			t.Fatalf("cascade state %s = %q, %v", id, state, err)
		}
	}
	if _, started, e := s.BeginExpiry(ctx, root.ID); e != nil || started {
		t.Fatalf("shared root was reclaimed: started=%t err=%v", started, e)
	}

	survivingDelete := acknowledgeDelete("surviving-session", 204)
	expiring, started, err := s.BeginExpiry(ctx, root.ID)
	if err != nil || !started || expiring.State != "expiring" {
		t.Fatalf("last confirmed delete did not reclaim promptly: root=%+v started=%t err=%v", expiring, started, err)
	}
	if _, _, err = s.ReserveSessionCreate(ctx, root.ID, "late-create", "", []byte(`{}`)); !errors.Is(err, ErrSessionCreateGone) {
		t.Fatalf("create crossed expiry fence: %v", err)
	}
	if err = s.FinishExpiry(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"delete-parent": parentDelete.ID, "surviving-session": survivingDelete.ID} {
		op, e := s.SessionDeleteOperation(ctx, root.ID, id)
		if e != nil || op.ID != want || op.Status == nil {
			t.Fatalf("redacted durable DELETE receipt for %s = %+v, %v", id, op, e)
		}
	}
	if _, err = s.SessionDeleteOperation(ctx, root.ID, "unknown-delete"); err == nil {
		t.Fatal("unknown DELETE receipt was matched")
	}
}

func TestConfirmedDeleteWaitsForPendingCreate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "pending-create")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state) VALUES('deleted-session',$1,'ready'),('pending-session',$1,'creating')`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO leases(id,root_id,until_at,activity) VALUES('pending-create-lease',$1,clock_timestamp()+interval '1 hour',true)`, root.ID); err != nil {
		t.Fatal(err)
	}
	op, err := s.RequestSessionDelete(ctx, root.ID, "deleted-session", "/api/session/deleted-session")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimOperation(ctx, op.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveOperation(ctx, claimed, 204, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, started, e := s.BeginExpiry(ctx, root.ID); e != nil || started {
		t.Fatalf("pending create was reclaimed: started=%t err=%v", started, e)
	}
	if _, err = s.db.Exec(ctx, `UPDATE sessions SET state='failed' WHERE id='pending-session'`); err != nil {
		t.Fatal(err)
	}
	if _, started, e := s.BeginExpiry(ctx, root.ID); e != nil || started {
		t.Fatalf("live lease did not retain worker: started=%t err=%v", started, e)
	}
	if _, err = s.db.Exec(ctx, `DELETE FROM leases WHERE id='pending-create-lease'`); err != nil {
		t.Fatal(err)
	}
	expiring, started, err := s.BeginExpiry(ctx, root.ID)
	if err != nil || !started || expiring.State != "expiring" {
		t.Fatalf("root remained after create and lease settled: root=%+v started=%t err=%v", expiring, started, err)
	}
}
func TestQueuedCreateDeleteIsCanceledAndAcknowledgedLocally(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "queued-delete")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	payload := json.RawMessage(`{"id":"ses_queued_delete","location":{"directory":"/work/root"}}`)
	createID, _, err := s.ReserveSessionCreate(ctx, root.ID, "ses_queued_delete", "", payload)
	if err != nil {
		t.Fatal(err)
	}
	deleteOp, err := s.RequestSessionDelete(ctx, root.ID, "ses_queued_delete", "/api/session/ses_queued_delete")
	if err != nil {
		t.Fatal(err)
	}
	if deleteOp.State != "done" || deleteOp.Status == nil || *deleteOp.Status != 204 {
		t.Fatalf("undispatched create DELETE was not safely acknowledged: %+v", deleteOp)
	}
	createOp, err := s.GetOperation(ctx, createID)
	if err != nil || createOp.State != "done" {
		t.Fatalf("queued create was not canceled: %+v err=%v", createOp, err)
	}
	var state string
	if err = s.db.QueryRow(ctx, `SELECT state FROM sessions WHERE id='ses_queued_delete'`).Scan(&state); err != nil || state != "deleted" {
		t.Fatalf("canceled session state=%q err=%v", state, err)
	}
	if _, started, e := s.BeginExpiry(ctx, root.ID); e != nil || !started {
		t.Fatalf("locally confirmed last delete did not release root: started=%t err=%v", started, e)
	}
}
func TestDispatchedCreateDeleteStillRequiresNativeAcknowledgement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "dispatched-delete")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)
	payload := json.RawMessage(`{"id":"ses_dispatched_delete","location":{"directory":"/work/root"}}`)
	createID, _, err := s.ReserveSessionCreate(ctx, root.ID, "ses_dispatched_delete", "", payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ClaimOperation(ctx, createID, "generation"); err != nil {
		t.Fatal(err)
	}
	deleteOp, err := s.RequestSessionDelete(ctx, root.ID, "ses_dispatched_delete", "/api/session/ses_dispatched_delete")
	if err != nil {
		t.Fatal(err)
	}
	if deleteOp.State != "queued" || deleteOp.Status != nil {
		t.Fatalf("dispatched create was acknowledged without native DELETE: %+v", deleteOp)
	}
	if _, started, err := s.BeginExpiry(ctx, root.ID); err != nil || started {
		t.Fatalf("pending native DELETE did not retain root: started=%t err=%v", started, err)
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
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='expiring' WHERE id=$1`, first.ID); err != nil {
		t.Fatal(err)
	}
	keyed = request
	keyed.Key = "request-1"
	if _, err = s.AdmitWorktree(ctx, keyed); !errors.Is(err, ErrSessionCreateGone) {
		t.Fatalf("worktree replay crossed expiry fence: %v", err)
	}
}
func TestConcurrentDirectSessionAdmissionReusesOneIsolatedRoot(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const sessionID = "ses_direct_retry"
	payload := json.RawMessage(`{"id":"ses_direct_retry","location":{"directory":"/workspace/project"}}`)
	const callers = 12
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.AdmitSessionCreate(ctx, "https://example.invalid/source", "/workspace/project", sessionID, payload)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	roots, err := s.Roots(ctx)
	if err != nil || len(roots) != 1 {
		t.Fatalf("direct retries allocated %d roots: %v", len(roots), err)
	}
	var sessions, creates int
	if err = s.db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id=$1`, sessionID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(ctx, `SELECT count(*) FROM operations WHERE id=$1 AND root_id=$2 AND kind='create'`, "create-"+sessionID, roots[0].ID).Scan(&creates); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 || creates != 1 {
		t.Fatalf("session/create reservations = %d/%d", sessions, creates)
	}
	if err = s.BindWorktree(ctx, roots[0].ID, "/work/isolated/"+roots[0].ID, "/data/worktrees/"+roots[0].ID); err != nil {
		t.Fatal(err)
	}
	directory := "/work/isolated/" + roots[0].ID
	if err = s.SetSessionCreateDirectory(ctx, roots[0].ID, directory); err != nil {
		t.Fatal(err)
	}
	if err = s.SetWorker(ctx, roots[0].ID, "claim", "sandbox", "generation-1"); err != nil {
		t.Fatal(err)
	}
	op, err := s.ClaimOperation(ctx, "create-"+sessionID, "generation-1")
	if err != nil {
		t.Fatal(err)
	}
	var queued map[string]any
	if err = json.Unmarshal(op.Body, &queued); err != nil {
		t.Fatal(err)
	}
	if got := queued["location"].(map[string]any)["directory"]; got != directory {
		t.Fatalf("native create location = %v, want isolated directory %q", got, directory)
	}
	response := json.RawMessage(`{"data":{"id":"ses_direct_retry","location":{"directory":"` + directory + `"}}}`)
	if err = s.ObserveSessionCreate(ctx, op, "", directory, 200, response, "application/json"); err != nil {
		t.Fatal(err)
	}
	status, result, contentType, err := s.SessionCreateResult(ctx, sessionID)
	if err != nil || status != 200 || contentType != "application/json" || string(result) != string(response) {
		t.Fatalf("native create result = %d %s %s, err=%v", status, contentType, result, err)

	}
	if _, err = s.RequestSessionDelete(ctx, roots[0].ID, sessionID, "/api/session/"+sessionID); err != nil {
		t.Fatal(err)
	}
	if err = s.AdmitSessionCreate(ctx, "https://example.invalid/source", "/workspace/project", sessionID, payload); !errors.Is(err, ErrSessionCreateGone) {
		t.Fatalf("deleted session ID retry error = %v", err)
	}

	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='expired' WHERE id=$1`, roots[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = s.AdmitSessionCreate(ctx, "https://example.invalid/source", "/workspace/project", sessionID, payload); !errors.Is(err, ErrSessionCreateGone) {
		t.Fatalf("expired session ID retry error = %v", err)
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
	if ok, err := s.BeginSuspend(ctx, root.ID, 2*time.Minute); err != nil || ok {
		t.Fatalf("stale observation suspended root: ok=%t err=%v", ok, err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET observed_at=clock_timestamp() WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.BeginSuspend(ctx, root.ID, 30*time.Minute); err != nil || ok {
		t.Fatalf("production grace suspended after only 3 minutes: ok=%t err=%v", ok, err)
	}
	if ok, err := s.BeginSuspend(ctx, root.ID, 2*time.Minute); err != nil || !ok {
		t.Fatalf("fresh idle observation failed to suspend: ok=%t err=%v", ok, err)
	}
}

func TestExpiryRequiresSevenDaysOfContinuousIdle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	prepareTestRoot(t, s, root)

	setIdle := func(idleSeconds, observationAgeSeconds int) {
		t.Helper()
		if _, err := s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp()-$2*interval '1 second',
			observed_at=clock_timestamp()-$3*interval '1 second' WHERE id=$1`, root.ID, idleSeconds, observationAgeSeconds); err != nil {
			t.Fatal(err)
		}
	}
	checkExpiry := func(want bool) {
		t.Helper()
		current, started, err := s.BeginExpiry(ctx, root.ID)
		if err != nil || started != want || (current.State == "expiring") != want {
			t.Fatalf("expiry = %s, %t, %v; want start=%t", current.State, started, err, want)
		}
	}

	setIdle(7*24*60*60-60, 0)
	checkExpiry(false)
	setIdle(7*24*60*60, 60)
	checkExpiry(false) // A stale active worker observation does not authorize deletion.

	if _, err := s.db.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,state) VALUES('accepted-prompt',$1,'prompt','session','accepted')`, root.ID); err != nil {
		t.Fatal(err)
	}
	if active, err := s.Demand(ctx, root.ID); err != nil || !active {
		t.Fatalf("accepted native prompt demand = %t, %v; want active", active, err)
	}
	if ok, err := s.BeginSuspend(ctx, root.ID, 30*time.Minute); err != nil || ok {
		t.Fatalf("accepted native prompt was suspended: ok=%t err=%v", ok, err)
	}
	setIdle(7*24*60*60, 0)
	checkExpiry(false) // An accepted native prompt remains demand until its result is observed.
	if _, err := s.db.Exec(ctx, `DELETE FROM operations WHERE id='accepted-prompt'`); err != nil {
		t.Fatal(err)
	}
	version, err := s.ActivityVersion(ctx, root.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordActivity(ctx, root.ID, "", version, true); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordActivity(ctx, root.ID, "", version, false); err != nil {
		t.Fatal(err)
	}
	checkExpiry(false) // A new idle sample after activity must start a new seven-day window.

	setIdle(7*24*60*60, 0)
	if ok, err := s.BeginSuspend(ctx, root.ID, 30*time.Minute); err != nil || !ok {
		t.Fatalf("suspend after seven days = %t, %v", ok, err)
	}
	if err := s.EndSuspend(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE roots SET observed_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	checkExpiry(true) // A parked worker does not need new native observations.
}

func TestFinishExpiryPurgesSessionDataAndKeepsIDFences(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://private.example/source", "private-project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='active',phase='prepared',directory='/private/source',native_root='/private/source/.worktree',claim_uid='private-claim',sandbox_uid='private-sandbox',generation='private-generation' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state,projection) VALUES('private-session',$1,'ready','{"secret":"private"}')`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO root_heads(root_id,session_id,state) VALUES($1,'private-session','ready')`, root.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RememberResource(ctx, "worker", "private-worker", root.ID, "private-generation"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Enqueue(ctx, root.ID, "prompt", "private-session", []byte(`{"secret":"private payload"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO leases(id,root_id,until_at,activity) VALUES('private-lease',$1,clock_timestamp()+interval '1 hour',true)`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE roots SET state='expiring' WHERE id=$1`, root.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishExpiry(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishExpiry(ctx, root.ID); err == nil {
		t.Fatal("expiry cleanup crossed a completed fence")
	}
	var state, source, project, directory, nativeRoot, claimUID, sandboxUID, generation string
	if err = s.db.QueryRow(ctx, `SELECT state,source,project,COALESCE(directory,''),COALESCE(native_root,''),claim_uid,sandbox_uid,generation FROM roots WHERE id=$1`, root.ID).
		Scan(&state, &source, &project, &directory, &nativeRoot, &claimUID, &sandboxUID, &generation); err != nil {
		t.Fatal(err)
	}
	if state != "expired" || source != "" || project != "" || directory != "" || nativeRoot != "" || claimUID != "" || sandboxUID != "" || generation != "" {
		t.Fatalf("expired root retained private metadata: %q %q %q %q %q %q %q %q", state, source, project, directory, nativeRoot, claimUID, sandboxUID, generation)
	}
	var sessions, heads, resources, leases, operations, projections int
	if err = s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions WHERE root_id=$1),
		(SELECT count(*) FROM root_heads WHERE root_id=$1),(SELECT count(*) FROM resources WHERE root_id=$1),
		(SELECT count(*) FROM leases WHERE root_id=$1),(SELECT count(*) FROM operations WHERE root_id=$1),
		(SELECT count(*) FROM sessions WHERE root_id=$1 AND projection IS NOT NULL)`, root.ID).
		Scan(&sessions, &heads, &resources, &leases, &operations, &projections); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 || heads != 0 || resources != 0 || leases != 0 || operations != 0 || projections != 0 {
		t.Fatalf("expired root cleanup: sessions=%d heads=%d resources=%d leases=%d operations=%d projections=%d", sessions, heads, resources, leases, operations, projections)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state) VALUES('private-session',$1,'ready')`, root.ID); err == nil {
		t.Fatal("expired session ID was reusable")
	}
	if err = s.FinishExpiry(ctx, root.ID); err == nil {
		t.Fatal("expiry cleanup crossed a completed fence")
	}
}

func TestSessionStartupIsOneDurableSnapshot(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	const sessionID = "ses_startup_snapshot"
	root, err := s.Admit(ctx, "https://example.invalid/source", "project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state) VALUES($1,$2,'creating')`, sessionID, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,status,state) VALUES($1,$2,'create',$3,202,'accepted')`, "create-"+sessionID, root.ID, sessionID); err != nil {
		t.Fatal(err)
	}
	got, err := s.SessionStartup(ctx, sessionID)
	if err != nil || got.SessionState != "creating" || got.RootState != "active" || got.RootPhase != "preparing" || got.OperationState != "accepted" || got.OperationStatus != 202 || got.DeletePending {
		t.Fatalf("startup snapshot=%+v err=%v", got, err)
	}
	if _, err = s.SessionStartup(ctx, "ses_unknown"); err == nil {
		t.Fatal("unknown session returned startup state")
	}
}
