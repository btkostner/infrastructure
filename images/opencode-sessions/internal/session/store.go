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
	ID, RootID, Kind, Subject, State, Attempt, Generation              string
	RequestKey, NativeID, Method, Path, ContentType, ResultContentType string
	NotificationBinding                                                string
	Payload                                                            json.RawMessage
	Body, Result                                                       []byte
	Status                                                             *int
	LeaseUntil                                                         *time.Time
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

func (s *Store) Admit(ctx context.Context, source, project string) (Root, error) {
	id, err := randomID()
	if err != nil {
		return Root{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Root{}, err
	}
	defer tx.Rollback(ctx)
	var root Root
	err = tx.QueryRow(ctx, `INSERT INTO roots(id,source,project) VALUES($1,$2,$3)
		RETURNING id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,
		claim_uid,sandbox_uid,generation,idle_since,observed_at`, id, source, project).
		Scan(&root.ID, &root.Source, &root.Project, &root.Directory, &root.NativeRoot, &root.State,
			&root.Phase, &root.ClaimUID, &root.SandboxUID, &root.Generation, &root.IdleSince, &root.ObservedAt)
	if err != nil {
		return Root{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload)
		VALUES($1,$2,'prepare',$2,'{}')`, "prepare-"+id, id); err != nil {
		return Root{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Root{}, err
	}
	return root, nil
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

func (s *Store) RootForSession(ctx context.Context, sessionID string) (Root, error) {
	var rootID string
	if err := s.db.QueryRow(ctx, `SELECT root_id FROM sessions WHERE id=$1`, sessionID).Scan(&rootID); err != nil {
		return Root{}, err
	}
	return s.Root(ctx, rootID)
}

func NewNativeSessionID() (string, error) {
	id, err := randomID()
	if err != nil {
		return "", err
	}
	return "ses_" + id, nil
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
	e = tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE root_id=$1 AND state='queued' ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`, rootID).Scan(&op.ID, &op.RootID, &op.Kind, &op.Subject, &op.Payload, &op.State, &op.Attempt, &op.Generation, &op.LeaseUntil, &op.RequestKey, &op.NativeID, &op.Method, &op.Path, &op.ContentType, &op.Body, &op.Status, &op.Result, &op.ResultContentType, &op.NotificationBinding)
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
	if e == nil {
		_, e = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID)
	}
	if e != nil {
		return Operation{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Operation{}, e
	}
	return op, nil
}
func (s *Store) Observe(ctx context.Context, op Operation, status int, result json.RawMessage) error {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	state := "uncertain"
	var kind, rootID, subject string
	if e = tx.QueryRow(ctx, `SELECT root_id FROM operations WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation).Scan(&rootID); e != nil {
		return e
	}
	if e = tx.QueryRow(ctx, `SELECT id FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootID); e != nil {
		return e
	}
	if e = tx.QueryRow(ctx, `SELECT kind,root_id,subject FROM operations WHERE id=$1 AND attempt=$2 AND generation=$3 FOR UPDATE`, op.ID, op.Attempt, op.Generation).Scan(&kind, &rootID, &subject); e != nil {
		return e
	}
	if kind == "delete" && (status >= 200 && status < 300 || status == 404) {
		state = "done"
	} else if status >= 200 && status < 300 {
		state = "done"
	}
	tag, e := tx.Exec(ctx, `UPDATE operations SET status=$4,result=$5,state=$6,lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation, status, result, state)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale operation observation")
	}
	if kind == "delete" && state == "done" {
		if e = retireCatalogTree(ctx, tx, rootID, subject); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `UPDATE roots SET delete_confirmed=true WHERE id=$1`, rootID); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); e != nil {
		return e
	}
	return tx.Commit(ctx)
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
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) CompleteDirect(ctx context.Context, id string, status int, uncertain bool) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootID string
	if err = tx.QueryRow(ctx, `SELECT root_id FROM operations WHERE id=$1`, id).Scan(&rootID); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT id FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootID); err != nil {
		return err
	}
	state := "accepted"
	if uncertain || status < 200 || status >= 300 {
		state = "uncertain"
	}
	tag, err := tx.Exec(ctx, `UPDATE operations SET state=$2,status=$3,lease_until=NULL WHERE id=$1 AND state='queued'`, id, state, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("operation was already resolved or fenced")
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); err != nil {
		return err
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
	tag, err := tx.Exec(ctx, `UPDATE sessions SET state='ready',projection=$3 WHERE id=$1 AND root_id=$2 AND parent_id IS NOT DISTINCT FROM NULLIF($4,'') AND state='creating' AND delete_pending=false`, sessionID, rootID, projection, parentID)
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
	tag, e := s.db.Exec(ctx, `UPDATE roots SET claim_uid=$2,sandbox_uid=$3,generation=$4,state='active',idle_since=NULL,observed_at=NULL,native_busy=false,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1 AND state NOT IN ('expiring','expired')`, rootID, claimUID, sandboxUID, generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("retired root cannot bind a worker")
	}
	return nil
}

func (s *Store) BindWorktree(ctx context.Context, rootID, directory, nativeRoot string) error {
	var bound bool
	err := s.db.QueryRow(ctx, `WITH bound AS (
		UPDATE roots SET directory=$2,native_root=$3,phase='prepared',updated_at=clock_timestamp()
		WHERE id=$1 AND state='active' AND (
			(phase='preparing' AND directory IS NULL) OR
			(phase='prepared' AND directory=$2 AND native_root=$3)
		) RETURNING id
	), completed AS (
		UPDATE operations SET state='done',lease_until=NULL
		WHERE root_id IN (SELECT id FROM bound) AND kind='prepare' AND state<>'done'
	) SELECT EXISTS(SELECT 1 FROM bound)`, rootID, directory, nativeRoot).Scan(&bound)
	if err != nil {
		return err
	}
	if !bound {
		return errors.New("worktree reservation is fenced or its directory is immutable")
	}
	return nil
}

// SetSessionCreateDirectory binds a direct create operation to its allocated native worktree.
func (s *Store) SetSessionCreateDirectory(ctx context.Context, rootID, directory string) error {
	tag, err := s.db.Exec(ctx, `UPDATE operations o SET
		payload=jsonb_set(o.payload,'{location}',jsonb_build_object('directory',$2::text),true),
		body=convert_to(jsonb_set(o.payload,'{location}',jsonb_build_object('directory',$2::text),true)::text,'UTF8')
		FROM roots r
		WHERE o.root_id=$1 AND o.kind='create' AND o.id='create-'||o.subject
		AND r.id=o.root_id AND r.state='active' AND r.phase='prepared' AND r.directory=$2 AND o.state='queued'
		AND EXISTS(SELECT 1 FROM operations p WHERE p.root_id=o.root_id AND p.kind='prepare' AND p.payload->>'sessionID'=o.subject)`,
		rootID, directory)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var count int
	if err = s.db.QueryRow(ctx, `SELECT count(*) FROM operations o JOIN roots r ON r.id=o.root_id
		WHERE o.root_id=$1 AND o.kind='create' AND o.id='create-'||o.subject
		AND r.state='active' AND r.phase='prepared' AND r.directory=$2 AND o.state IN ('queued','running','done')
		AND EXISTS(SELECT 1 FROM operations p WHERE p.root_id=o.root_id AND p.kind='prepare' AND p.payload->>'sessionID'=o.subject)`,
		rootID, directory).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	return errors.New("direct session create operation is no longer queued")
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

func (s *Store) Demand(ctx context.Context, rootID string) (bool, error) {
	var busy bool
	err := s.db.QueryRow(ctx, `SELECT ((SELECT count(*) FROM operations WHERE root_id=$1 AND state IN ('queued','running','accepted','uncertain')) + (SELECT count(*) FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity) > 0) OR (r.state='active' AND r.native_busy) FROM roots r WHERE r.id=$1`, rootID).Scan(&busy)
	return busy, err
}
func (s *Store) IdleSince(ctx context.Context, rootID string) (*time.Time, error) {
	var t *time.Time
	e := s.db.QueryRow(ctx, `SELECT idle_since FROM roots WHERE id=$1 AND state='active'`, rootID).Scan(&t)
	return t, e
}
func (s *Store) BeginSuspend(ctx context.Context, rootID string, idleGrace time.Duration) (bool, error) {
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
	var ready bool
	e = tx.QueryRow(ctx, `SELECT COALESCE(idle_since <= clock_timestamp()-$2*interval '1 second'
		AND observed_at >= clock_timestamp()-interval '30 seconds'
		AND NOT native_busy, false)
		AND NOT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','accepted','uncertain'))
		AND NOT EXISTS(SELECT 1 FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)
		FROM roots WHERE id=$1`, rootID, int64(idleGrace/time.Second)).Scan(&ready)
	if e != nil {
		return false, e
	}
	if !ready {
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
	if _, err = tx.Exec(ctx, `UPDATE roots SET state='active',idle_since=NULL,observed_at=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload) VALUES($1,$2,'wake','wake','{}')`, id, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompleteWake(ctx context.Context, rootID string) error {
	_, err := s.db.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL WHERE root_id=$1 AND kind='wake' AND state IN ('queued','uncertain')`, rootID)
	return err
}

const idleExpiry = 7 * 24 * time.Hour

func (s *Store) BeginExpiry(ctx context.Context, rootID string) (Root, bool, error) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return Root{}, false, e
	}
	defer tx.Rollback(ctx)
	var r Root
	var abandoned, expiredIdle bool
	var deleteConfirmed bool
	e = tx.QueryRow(ctx, `SELECT id,source,project,COALESCE(directory,''),COALESCE(native_root,''),state,phase,claim_uid,sandbox_uid,generation,idle_since,observed_at,
		phase='failed' OR (phase='preparing' AND created_at <= clock_timestamp()-interval '15 minutes'),
		delete_confirmed,
		COALESCE(delete_confirmed OR idle_since <= clock_timestamp()-$2*interval '1 second'
			AND (state <> 'active' OR observed_at >= clock_timestamp()-interval '30 seconds'), false)
		FROM roots WHERE id=$1 FOR UPDATE`, rootID, int64(idleExpiry/time.Second)).
		Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt, &abandoned, &deleteConfirmed, &expiredIdle)
	if e != nil {
		return Root{}, false, e
	}
	if r.State == "expired" || r.State == "expiring" {
		return r, false, nil
	}
	if abandoned {
		// A queued prepare is demand, not a reason to keep an unfulfilled reservation forever.
		if _, e = tx.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL
			WHERE root_id=$1 AND kind='prepare' AND state<>'done'`, rootID); e != nil {
			return Root{}, false, e
		}
	} else {
		if !expiredIdle {
			return r, false, nil
		}
		var busy bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','accepted','uncertain'))
			OR EXISTS(SELECT 1 FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)
			OR native_busy
			OR ($2 AND EXISTS(SELECT 1 FROM sessions WHERE root_id=$1 AND state IN ('creating','ready')))
			FROM roots WHERE id=$1`, rootID, deleteConfirmed).Scan(&busy)
		if e != nil || busy {
			return r, false, e
		}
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
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE roots SET state='expired',source='',project='',directory=NULL,native_root=NULL,
		claim_uid='',sandbox_uid='',generation='',idle_since=NULL,observed_at=NULL,native_busy=false,
		updated_at=clock_timestamp() WHERE id=$1 AND state='expiring'`, rootID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("expiry fence lost")
	}
	for _, query := range []string{
		`DELETE FROM root_heads WHERE root_id=$1`,
		`DELETE FROM resources WHERE root_id=$1`,
		`DELETE FROM leases WHERE root_id=$1`,
		`DELETE FROM operations WHERE root_id=$1 AND NOT (kind='delete' AND state='done' AND (status BETWEEN 200 AND 299 OR status=404))`,
		`UPDATE operations SET payload='{}',result=NULL,body=NULL,content_type='',result_content_type='',notification_binding=NULL,attempt='',generation='',lease_until=NULL WHERE root_id=$1 AND kind='delete' AND state='done' AND (status BETWEEN 200 AND 299 OR status=404)`,
	} {
		if _, err = tx.Exec(ctx, query, rootID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET parent_id=NULL,state='retired',projection=NULL WHERE root_id=$1`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) RememberResource(ctx context.Context, kind, id, rootID, generation string) error {
	tag, e := s.db.Exec(ctx, `INSERT INTO resources(kind,id,root_id,generation) VALUES($1,$2,$3,$4) ON CONFLICT(kind,id) DO UPDATE SET generation=EXCLUDED.generation WHERE resources.root_id=EXCLUDED.root_id`, kind, id, rootID, generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("resource ID already belongs to another root")
	}
	return nil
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
	e = s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM roots WHERE state='active'),(SELECT count(*) FROM operations WHERE state IN ('queued','running','accepted','uncertain'))`).Scan(&active, &queued)
	return
}
func (s *Store) MarkUncertain(ctx context.Context, op Operation) error {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var rootID string
	if e = tx.QueryRow(ctx, `SELECT root_id FROM operations WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation).Scan(&rootID); e != nil {
		return e
	}
	if e = tx.QueryRow(ctx, `SELECT id FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootID); e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, `UPDATE operations SET state='uncertain',lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale operation attempt")
	}
	if _, e = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
