package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"strings"
	"time"
)

type Store struct{ db *pgxpool.Pool }
type Root struct {
	ID, Source, Project, Directory, NativeRoot, State, Phase, ClaimUID, SandboxUID, Generation string
	IdleSince, ObservedAt                                                                      *time.Time
}
type Operation struct {
	ID, RootID, Kind, Subject, State, Attempt, Generation string
	Payload                                               json.RawMessage
	LeaseUntil                                            *time.Time
}

func New(db *pgxpool.Pool) *Store { return &Store{db: db} }
func (s *Store) Migrate(ctx context.Context, schema string) error {
	_, err := s.db.Exec(ctx, schema)
	return err
}
func randomID() (string, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}

// Admit atomically reserves an immutable root incarnation and records durable bootstrap demand.
func (s *Store) Admit(ctx context.Context, source, project string) (Root, error) {
	id, e := randomID()
	if e != nil {
		return Root{}, e
	}
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return Root{}, e
	}
	defer tx.Rollback(ctx)
	var r Root
	e = tx.QueryRow(ctx, `INSERT INTO roots(id,source,project) VALUES($1,$2,$3) RETURNING id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,claim_uid,sandbox_uid,generation,idle_since,observed_at`, id, source, project).Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt)
	if e != nil {
		return Root{}, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload) VALUES($1,$2,'prepare',$2,'{}')`, "prepare-"+id, id)
	if e != nil {
		return Root{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Root{}, e
	}
	return r, nil
}
func (s *Store) Root(ctx context.Context, id string) (Root, error) {
	var r Root
	e := s.db.QueryRow(ctx, `SELECT id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,claim_uid,sandbox_uid,generation,idle_since,observed_at FROM roots WHERE id=$1`, id).Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt)
	return r, e
}
func (s *Store) Roots(ctx context.Context) ([]Root, error) {
	rows, e := s.db.Query(ctx, `SELECT id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,claim_uid,sandbox_uid,generation,idle_since,observed_at FROM roots WHERE state NOT IN ('expired') ORDER BY created_at`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Root{}
	for rows.Next() {
		var r Root
		if e = rows.Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) ResolveSession(ctx context.Context, id string) (Root, error) {
	var rootID string
	e := s.db.QueryRow(ctx, `SELECT root_id FROM sessions WHERE id=$1 AND state NOT IN ('retired','deleted')`, id).Scan(&rootID)
	if e != nil {
		return Root{}, e
	}
	return s.Root(ctx, rootID)
}
func (s *Store) ResolveDirectory(ctx context.Context, d string) (Root, error) {
	var id string
	e := s.db.QueryRow(ctx, `SELECT id FROM roots WHERE directory=$1 AND state NOT IN ('expiring','expired')`, d).Scan(&id)
	if e != nil {
		return Root{}, e
	}
	return s.Root(ctx, id)
}

// ClaimNext leases one queued action. Expired leases are not automatically replayed unless the operation is idempotent.
func (s *Store) ClaimNext(ctx context.Context, rootID, generation string) (Operation, error) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return Operation{}, e
	}
	defer tx.Rollback(ctx)
	var state string
	var currentGen string
	if e = tx.QueryRow(ctx, `SELECT state,generation FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state, &currentGen); e != nil {
		return Operation{}, e
	}
	if state != "active" || (currentGen != "" && currentGen != generation) {
		return Operation{}, pgx.ErrNoRows
	}
	var op Operation
	e = tx.QueryRow(ctx, `SELECT id,root_id,kind,subject,payload,state,attempt,generation,lease_until FROM operations WHERE root_id=$1 AND state='queued' ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`, rootID).Scan(&op.ID, &op.RootID, &op.Kind, &op.Subject, &op.Payload, &op.State, &op.Attempt, &op.Generation, &op.LeaseUntil)
	if e != nil {
		return Operation{}, e
	}
	op.Attempt, e = randomID()
	if e != nil {
		return Operation{}, e
	}
	op.Generation = generation
	op.State = "running"
	_, e = tx.Exec(ctx, `UPDATE operations SET state='running',attempt=$2,generation=$3,lease_until=clock_timestamp()+interval '30 seconds' WHERE id=$1`, op.ID, op.Attempt, generation)
	if e != nil {
		return Operation{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Operation{}, e
	}
	return op, nil
}
func (s *Store) Observe(ctx context.Context, op Operation, status int, result json.RawMessage) error {
	tag, e := s.db.Exec(ctx, `UPDATE operations SET status=$4,result=$5,state=CASE WHEN $4 BETWEEN 200 AND 299 THEN 'done' WHEN $4 BETWEEN 400 AND 499 THEN 'done' ELSE 'uncertain' END,lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation, status, result)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale operation observation")
	}
	return nil
}
func (s *Store) Enqueue(ctx context.Context, rootID, kind, subject string, payload json.RawMessage) (string, error) {
	id, err := randomID()
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state); err != nil {
		return "", err
	}
	if state != "active" {
		return "", fmt.Errorf("session root is fenced in %s", state)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload) VALUES($1,$2,$3,$4,$5)`, id, rootID, kind, subject, payload); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) CompleteDirect(ctx context.Context, id string, status int, uncertain bool) error {
	state := "done"
	if uncertain {
		state = "uncertain"
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE operations SET state=$2,status=$3,lease_until=NULL WHERE id=$1 AND state='queued'`, id, state, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("operation was already resolved or fenced")
	}
	if state == "done" {
		var rootID string
		if err = tx.QueryRow(ctx, `SELECT root_id FROM operations WHERE id=$1`, id).Scan(&rootID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp(),observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND NOT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain'))`, rootID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (s *Store) Bind(ctx context.Context, rootID, sessionID, parentID, directory string, projection json.RawMessage) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootState, existingDirectory string
	if err = tx.QueryRow(ctx, `SELECT state,COALESCE(directory,'') FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootState, &existingDirectory); err != nil {
		return err
	}
	if rootState != "active" {
		return fmt.Errorf("session root is fenced in %s", rootState)
	}
	if existingDirectory != "" && existingDirectory != directory {
		return errors.New("root directory is immutable")
	}
	if parentID == "" {
		var headID, headState string
		if err = tx.QueryRow(ctx, `SELECT session_id,state FROM root_heads WHERE root_id=$1 FOR UPDATE`, rootID).Scan(&headID, &headState); err != nil {
			return err
		}
		if headID != sessionID || headState == "retired" {
			return errors.New("root session reservation was retired or replaced")
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE sessions SET state='ready',projection=$3 WHERE id=$1 AND root_id=$2 AND parent_id IS NOT DISTINCT FROM NULLIF($4,'') AND state='creating'`, sessionID, rootID, projection, parentID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		var state string
		if err = tx.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1 AND root_id=$2`, sessionID, rootID).Scan(&state); err != nil {
			return err
		}
		if state != "ready" {
			return errors.New("session binding was retired or changed")
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET directory=$2,phase='prepared',updated_at=clock_timestamp() WHERE id=$1`, rootID, directory); err != nil {
		return err
	}
	if parentID == "" {
		if _, err = tx.Exec(ctx, `UPDATE root_heads SET state='ready' WHERE root_id=$1 AND session_id=$2 AND state='creating'`, rootID, sessionID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (s *Store) SetWorker(ctx context.Context, rootID, claimUID, sandboxUID, generation string) error {
	tag, e := s.db.Exec(ctx, `UPDATE roots SET claim_uid=$2,sandbox_uid=$3,generation=$4,state='active',updated_at=clock_timestamp() WHERE id=$1 AND state NOT IN ('expiring','expired')`, rootID, claimUID, sandboxUID, generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("retired root cannot bind a worker")
	}
	return nil
}

func (s *Store) BindWorktree(ctx context.Context, rootID, directory, nativeRoot string) error {
	tag, err := s.db.Exec(ctx, `UPDATE roots SET directory=$2,native_root=$3,phase='prepared',updated_at=clock_timestamp() WHERE id=$1 AND state='active' AND directory IS NULL`, rootID, directory, nativeRoot)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	root, err := s.Root(ctx, rootID)
	if err != nil {
		return err
	}
	if root.Directory == directory && root.NativeRoot == nativeRoot {
		return nil
	}
	return errors.New("root directory is immutable")
}

func (s *Store) RootByResourceName(ctx context.Context, name string) (Root, error) {
	if !strings.HasPrefix(name, "oc-") || len(name) != 27 {
		return Root{}, pgx.ErrNoRows
	}
	rows, err := s.db.Query(ctx, `SELECT id FROM roots WHERE id LIKE $1 AND state NOT IN ('expiring','expired') LIMIT 2`, name[3:]+"%")
	if err != nil {
		return Root{}, err
	}
	defer rows.Close()
	var id string
	if !rows.Next() {
		return Root{}, pgx.ErrNoRows
	}
	if err = rows.Scan(&id); err != nil {
		return Root{}, err
	}
	if rows.Next() {
		return Root{}, errors.New("ambiguous worker resource name")
	}
	if err = rows.Err(); err != nil {
		return Root{}, err
	}
	return s.Root(ctx, id)
}

func (s *Store) CompletePrepare(ctx context.Context, rootID string) error {
	_, err := s.db.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL WHERE root_id=$1 AND kind='prepare' AND state IN ('queued','uncertain')`, rootID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp(),observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND state='active' AND phase='prepared'`, rootID)
	return err
}
func (s *Store) Touch(ctx context.Context, rootID string, busy bool) error {
	if busy {
		_, e := s.db.Exec(ctx, `UPDATE roots SET idle_since=NULL,observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND state='active'`, rootID)
		return e
	}
	_, e := s.db.Exec(ctx, `UPDATE roots SET idle_since=COALESCE(idle_since,clock_timestamp()),observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND state='active'`, rootID)
	return e
}
func (s *Store) Demand(ctx context.Context, rootID string) (bool, error) {
	var n int
	e := s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain')) + (SELECT count(*) FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)`, rootID).Scan(&n)
	return n > 0, e
}
func (s *Store) IdleSince(ctx context.Context, rootID string) (*time.Time, error) {
	var t *time.Time
	e := s.db.QueryRow(ctx, `SELECT idle_since FROM roots WHERE id=$1 AND state='active'`, rootID).Scan(&t)
	return t, e
}
func (s *Store) BeginSuspend(ctx context.Context, rootID string) (bool, error) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return false, e
	}
	defer tx.Rollback(ctx)
	var state string
	e = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state)
	if e != nil {
		return false, e
	}
	if state != "active" {
		return false, nil
	}
	var busy bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain')) OR EXISTS(SELECT 1 FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)`, rootID).Scan(&busy)
	if e != nil {
		return false, e
	}
	var idle *time.Time
	e = tx.QueryRow(ctx, `SELECT idle_since FROM roots WHERE id=$1`, rootID).Scan(&idle)
	if e != nil {
		return false, e
	}
	if busy || idle == nil || time.Since(*idle) < 2*time.Minute {
		return false, nil
	}
	_, e = tx.Exec(ctx, `UPDATE roots SET state='suspending',updated_at=clock_timestamp() WHERE id=$1 AND state='active'`, rootID)
	if e != nil {
		return false, e
	}
	if e = tx.Commit(ctx); e != nil {
		return false, e
	}
	return true, nil
}
func (s *Store) EndSuspend(ctx context.Context, rootID string, parked bool) error {
	next := "active"
	if parked {
		next = "parked"
	}
	tag, e := s.db.Exec(ctx, `UPDATE roots SET state=$2,updated_at=clock_timestamp() WHERE id=$1 AND state='suspending'`, rootID, next)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("suspend fence lost")
	}
	return nil
}
func (s *Store) Wake(ctx context.Context, rootID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state); err != nil {
		return err
	}
	if state == "active" {
		return tx.Commit(ctx)
	}
	if state != "parked" && state != "suspending" {
		return fmt.Errorf("session root is fenced in %s", state)
	}
	id, err := randomID()
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET state='active',idle_since=NULL,observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload) VALUES($1,$2,'prompt','wake','{}')`, id, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompleteWake(ctx context.Context, rootID string) error {
	_, err := s.db.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL WHERE root_id=$1 AND kind='prompt' AND subject='wake' AND state IN ('queued','uncertain')`, rootID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp(),observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND state='active' AND NOT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain'))`, rootID)
	return err
}
func (s *Store) BeginExpiry(ctx context.Context, rootID string) (Root, bool, error) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return Root{}, false, e
	}
	defer tx.Rollback(ctx)
	var r Root
	e = tx.QueryRow(ctx, `SELECT id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,claim_uid,sandbox_uid,generation,idle_since,observed_at FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt)
	if e != nil {
		return Root{}, false, e
	}
	if r.State == "expired" || r.State == "expiring" {
		return r, false, nil
	}
	var busy bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain')) OR EXISTS(SELECT 1 FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)`, rootID).Scan(&busy)
	if e != nil {
		return Root{}, false, e
	}
	if busy || r.IdleSince == nil || time.Since(*r.IdleSince) < 168*time.Hour {
		return r, false, nil
	}
	_, e = tx.Exec(ctx, `UPDATE roots SET state='expiring',updated_at=clock_timestamp() WHERE id=$1`, rootID)
	if e != nil {
		return Root{}, false, e
	}
	_, e = tx.Exec(ctx, `UPDATE sessions SET state='retired' WHERE root_id=$1`, rootID)
	if e != nil {
		return Root{}, false, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Root{}, false, e
	}
	r.State = "expiring"
	return r, true, nil
}
func (s *Store) FinishExpiry(ctx context.Context, rootID string) error {
	tag, e := s.db.Exec(ctx, `UPDATE roots SET state='expired',updated_at=clock_timestamp() WHERE id=$1 AND state='expiring'`, rootID)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("expiry fence lost")
	}
	return nil
}
func (s *Store) RememberResource(ctx context.Context, kind, id, rootID, generation string) error {
	_, e := s.db.Exec(ctx, `INSERT INTO resources(kind,id,root_id,generation) VALUES($1,$2,$3,$4) ON CONFLICT(kind,id) DO UPDATE SET root_id=EXCLUDED.root_id,generation=EXCLUDED.generation`, kind, id, rootID, generation)
	return e
}
func (s *Store) Resources(ctx context.Context, rootID string) (map[string]string, error) {
	rows, e := s.db.Query(ctx, `SELECT kind,id FROM resources WHERE root_id=$1`, rootID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var k, id string
		if e = rows.Scan(&k, &id); e != nil {
			return nil, e
		}
		m[k] = id
	}
	return m, rows.Err()
}
func (s *Store) Stats(ctx context.Context) (active, queued int, e error) {
	e = s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM roots WHERE state='active'),(SELECT count(*) FROM operations WHERE state IN ('queued','running','uncertain'))`).Scan(&active, &queued)
	return
}
func (s *Store) MarkUncertain(ctx context.Context, op Operation) error {
	tag, e := s.db.Exec(ctx, `UPDATE operations SET state='uncertain',lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale operation attempt")
	}
	return nil
}
