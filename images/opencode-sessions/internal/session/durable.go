package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

var ErrMutationConflict = errors.New("idempotency key conflicts with a different mutation")

type Mutation struct {
	Key, Kind, Subject, NativeID, Method, Path, ContentType string
	NotificationCallback                                  string
	Body                                                   []byte
}


type SessionProjection struct {
	ID, RootID, ParentID string
	Projection           json.RawMessage
}

const operationColumns = `id,root_id,kind,subject,payload,state,attempt,generation,lease_until,COALESCE(request_key,''),native_id,method,path,content_type,body,status,result,result_content_type,COALESCE(notification_binding,'')`

func scanOperation(row pgx.Row) (Operation, error) {
	var op Operation
	err := row.Scan(&op.ID, &op.RootID, &op.Kind, &op.Subject, &op.Payload, &op.State, &op.Attempt, &op.Generation, &op.LeaseUntil, &op.RequestKey, &op.NativeID, &op.Method, &op.Path, &op.ContentType, &op.Body, &op.Status, &op.Result, &op.ResultContentType, &op.NotificationBinding)
	return op, err
}

// WorktreeAdmission identifies a request against the configured repository catalog.
type WorktreeAdmission struct {
	Source, Project, From, Branch, Key string
	AllowLegacyReplay                  bool
}

// AdmitWorktree reserves a new root unless an explicit key replays the same request.
func (s *Store) AdmitWorktree(ctx context.Context, in WorktreeAdmission) (Root, error) {
	id, err := randomID()
	if err != nil {
		return Root{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Root{}, err
	}
	defer tx.Rollback(ctx)
	// A NULL key never conflicts with client keys or with another headerless request.
	tag, err := tx.Exec(ctx, `INSERT INTO roots(id,source,project,admission_key)
		VALUES($1,$2,$3,NULLIF($4,'')) ON CONFLICT(source,project,admission_key)
		WHERE admission_key IS NOT NULL DO NOTHING`, id, in.Source, in.Project, in.Key)
	if err != nil {
		return Root{}, err
	}
	root := Root{ID: id, Source: in.Source, Project: in.Project, State: "active", Phase: "preparing"}
	if tag.RowsAffected() == 1 {
		_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload)
			VALUES('prepare-'||$1,$1,'prepare',$1,jsonb_build_object('from',$2::text,'branch',$3::text))`,
			id, in.From, in.Branch)
	} else {
		var from, branch string
		err = tx.QueryRow(ctx, `SELECT r.id,COALESCE(r.directory,''),COALESCE(r.native_root,''),r.state,r.phase,
			r.claim_uid,r.sandbox_uid,r.generation,r.idle_since,r.observed_at,
			COALESCE(o.payload->>'from',''),COALESCE(o.payload->>'branch','')
			FROM roots r JOIN operations o ON o.id='prepare-'||r.id
			WHERE r.source=$1 AND r.project=$2 AND r.admission_key=$3 FOR UPDATE OF r`, in.Source, in.Project, in.Key).
			Scan(&root.ID, &root.Directory, &root.NativeRoot, &root.State, &root.Phase,
				&root.ClaimUID, &root.SandboxUID, &root.Generation, &root.IdleSince, &root.ObservedAt, &from, &branch)
		if err == nil && (root.State == "expiring" || root.State == "expired") {
			return Root{}, ErrSessionCreateGone
		}
		if err == nil && (branch != in.Branch || from != in.From && !(from == "" && in.AllowLegacyReplay)) {
			return Root{}, ErrMutationConflict
		}
	}
	if err != nil {
		return Root{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Root{}, err
	}
	return root, nil
}

type WorktreeDirectory struct {
	Directory string `json:"directory"`
}

func (s *Store) ListWorktreeDirectories(ctx context.Context, projectID string) ([]WorktreeDirectory, error) {
	// roots.project is reserved for admission identity. Only roots without any
	// session can still use their explicit admission project for discovery.
	rows, err := s.db.Query(ctx, `
		SELECT r.directory
		FROM roots r
		WHERE r.phase='prepared' AND r.state NOT IN ('expiring','expired') AND r.directory<>''
		AND (
			EXISTS (SELECT 1 FROM sessions s WHERE s.root_id=r.id AND s.projection #>> '{data,projectID}'=$1)
			OR (r.project=$1 AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.root_id=r.id))
		)
		ORDER BY r.created_at, r.id`, projectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WorktreeDirectory, error) {
		var worktree WorktreeDirectory
		err := row.Scan(&worktree.Directory)
		return worktree, err
	})
}

func (s *Store) WorktreeBranch(ctx context.Context, rootID string) (string, error) {
	var branch string
	err := s.db.QueryRow(ctx, `SELECT COALESCE(payload->>'branch','') FROM operations WHERE id='prepare-'||$1`, rootID).Scan(&branch)
	return branch, err
}

func (s *Store) FailWorktree(ctx context.Context, rootID string) error {
	_, err := s.db.Exec(ctx, `UPDATE roots SET phase='failed',updated_at=clock_timestamp()
		WHERE id=$1 AND state='active' AND phase='preparing'`, rootID)
	return err
}

// EnqueueMutation durably records the exact native request before any worker lookup.
// The root lock serializes it with expiry and makes retry identity transactional.
func (s *Store) EnqueueMutation(ctx context.Context, rootID string, m Mutation) (Operation, error) {
	if m.Method == "" || m.Path == "" {
		return Operation{}, errors.New("mutation method and path are required")
	}
	keyed := m.Key != ""
	if !keyed {
		var err error
		m.Key, err = randomID()
		if err != nil {
			return Operation{}, err
		}
	}
	if m.Kind == "" {
		m.Kind = "mutation"
	}
	id, err := randomID()
	if err != nil {
		return Operation{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback(ctx)
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state); err != nil {
		return Operation{}, err
	}
	if state != "active" && state != "parked" && state != "suspending" {
		return Operation{}, fmt.Errorf("session root is fenced in %s", state)
	}
	if keyed {
		_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,request_key,native_id,method,path,content_type,body,payload,notification_binding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,'')) ON CONFLICT DO NOTHING`, id, rootID, m.Kind, m.Subject, m.Key, m.NativeID, m.Method, m.Path, m.ContentType, m.Body, json.RawMessage(`{}`), m.NotificationCallback)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,native_id,method,path,content_type,body,payload,notification_binding) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''))`, id, rootID, m.Kind, m.Subject, m.NativeID, m.Method, m.Path, m.ContentType, m.Body, json.RawMessage(`{}`), m.NotificationCallback)
	}
	if err != nil {
		return Operation{}, err
	}
	var op Operation
	if m.Kind == "prompt" {
		op, err = scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE root_id=$1 AND kind='prompt' AND native_id=$2 FOR UPDATE`, rootID, m.NativeID))
	} else if keyed {
		op, err = scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE root_id=$1 AND request_key=$2 FOR UPDATE`, rootID, m.Key))
	} else {
		op, err = scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE id=$1 FOR UPDATE`, id))
	}
	if err != nil {
		return Operation{}, err
	}
	if op.Kind != m.Kind || op.Subject != m.Subject || op.NativeID != m.NativeID || op.Method != m.Method || op.Path != m.Path || op.ContentType != m.ContentType || string(op.Body) != string(m.Body) || op.NotificationBinding != m.NotificationCallback {
		return Operation{}, ErrMutationConflict
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return Operation{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Operation{}, err
	}
	return op, nil
}

func (s *Store) GetOperation(ctx context.Context, id string) (Operation, error) {
	return scanOperation(s.db.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE id=$1`, id))
}

func (s *Store) ClaimOperation(ctx context.Context, id, generation string) (Operation, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback(ctx)
	var rootID, state, current string
	if err = tx.QueryRow(ctx, `SELECT o.root_id,r.state,r.generation FROM operations o JOIN roots r ON r.id=o.root_id WHERE o.id=$1 FOR UPDATE OF r`, id).Scan(&rootID, &state, &current); err != nil {
		return Operation{}, err
	}
	if state != "active" || (current != "" && current != generation) {
		return Operation{}, pgx.ErrNoRows
	}
	op, err := scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE id=$1 AND state='queued' FOR UPDATE`, id))
	if err != nil {
		return Operation{}, err
	}
	op.Attempt, err = randomID()
	if err != nil {
		return Operation{}, err
	}
	op.Generation = generation
	op.State = "running"
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='running',attempt=$2,generation=$3,lease_until=clock_timestamp()+interval '30 seconds' WHERE id=$1`, id, op.Attempt, generation); err != nil {
		return Operation{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return Operation{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Operation{}, err
	}
	return op, nil
}

func (s *Store) PendingOperations(ctx context.Context, rootID string) ([]Operation, error) {
	rows, err := s.db.Query(ctx, `SELECT `+operationColumns+` FROM operations WHERE ($1='' OR root_id=$1) AND state IN ('queued','running','accepted','uncertain') ORDER BY created_at,id`, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Operation{}
	for rows.Next() {
		op, e := scanOperation(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func (s *Store) AcceptOperation(ctx context.Context, op Operation, status int, result []byte, contentType string) error {
	return s.recordNativeResult(ctx, op, "accepted", status, result, contentType)
}

func (s *Store) ObserveOperation(ctx context.Context, op Operation, status int, result []byte, contentType string) error {
	return s.recordNativeResult(ctx, op, "done", status, result, contentType)
}

func (s *Store) recordNativeResult(ctx context.Context, op Operation, state string, status int, result []byte, contentType string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootID string
	if err = tx.QueryRow(ctx, `SELECT root_id FROM operations WHERE id=$1 AND attempt=$2 AND generation=$3`, op.ID, op.Attempt, op.Generation).Scan(&rootID); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT id FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE operations SET state=$4,status=$5,result=$6,result_content_type=$7,lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3 AND state='running'`, op.ID, op.Attempt, op.Generation, state, status, result, contentType)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale operation acknowledgement")
	}
	if op.Kind == "delete" && (status >= 200 && status < 300 || status == 404) {
		if err = retireCatalogTree(ctx, tx, rootID, op.Subject); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE roots SET delete_confirmed=true WHERE id=$1`, rootID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) SettleAcceptedPrompt(ctx context.Context, rootID, nativeID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id string
	err = tx.QueryRow(ctx, `SELECT id FROM operations WHERE root_id=$1 AND kind='prompt' AND native_id=$2 AND state='accepted' FOR UPDATE`, rootID, nativeID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='done' WHERE id=$1 AND state='accepted'`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) ActivityVersion(ctx context.Context, rootID, generation string) (int64, error) {
	var v int64
	err := s.db.QueryRow(ctx, `SELECT activity_version FROM roots WHERE id=$1 AND state='active' AND generation=$2`, rootID, generation).Scan(&v)
	return v, err
}

// RecordActivity accepts only a sample taken against the same worker and version.
func (s *Store) RecordActivity(ctx context.Context, rootID, generation string, version int64, busy bool) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE roots SET native_busy=$4,observed_at=clock_timestamp(),idle_since=CASE WHEN $4 THEN NULL WHEN idle_since IS NULL THEN clock_timestamp() ELSE idle_since END,updated_at=clock_timestamp() WHERE id=$1 AND generation=$2 AND activity_version=$3 AND state='active'`, rootID, generation, version, busy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale native activity observation")
	}
	var ops, leases int
	if err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM operations WHERE root_id=$1 AND state IN ('queued','running','accepted','uncertain')),(SELECT count(*) FROM leases WHERE root_id=$1 AND until_at>clock_timestamp() AND activity)`, rootID).Scan(&ops, &leases); err != nil {
		return err
	}
	if !busy && (ops > 0 || leases > 0) {
		if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL WHERE id=$1`, rootID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) RecordClaim(ctx context.Context, rootID, claimUID string) error {
	tag, err := s.db.Exec(ctx, `UPDATE roots SET claim_uid=$2,updated_at=clock_timestamp() WHERE id=$1 AND state NOT IN ('expiring','expired')`, rootID, claimUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("retired root cannot bind a claim")
	}
	return nil
}

// AdoptWorker atomically advances a verified worker generation and completes wake only for the snapshot supplied.
func (s *Store) AdoptWorker(ctx context.Context, expected Root, sandboxUID, generation string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE roots SET sandbox_uid=$6,generation=$7,state='active',idle_since=NULL,observed_at=NULL,native_busy=false,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1 AND claim_uid=$2 AND sandbox_uid=$3 AND generation=$4 AND state=$5 AND phase=$8`, expected.ID, expected.ClaimUID, expected.SandboxUID, expected.Generation, expected.State, sandboxUID, generation, expected.Phase)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("worker adoption snapshot is stale")
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL WHERE root_id=$1 AND kind='wake' AND state IN ('queued','uncertain')`, expected.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) ListSessions(ctx context.Context, rootID string) ([]SessionProjection, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id,s.root_id,COALESCE(s.parent_id,''),s.projection FROM sessions s JOIN roots r ON r.id=s.root_id WHERE s.state='ready' AND r.state NOT IN ('expiring','expired') AND ($1='' OR s.root_id=$1) ORDER BY s.id`, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionProjection{}
	for rows.Next() {
		var v SessionProjection
		if err = rows.Scan(&v.ID, &v.RootID, &v.ParentID, &v.Projection); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SessionDetailProjection(ctx context.Context, rootID, sessionID string) (json.RawMessage, error) {
	var projection json.RawMessage
	err := s.db.QueryRow(ctx, `SELECT s.projection FROM sessions s JOIN roots r ON r.id=s.root_id WHERE s.id=$1 AND s.root_id=$2 AND s.state='ready' AND r.state NOT IN ('expiring','expired')`, sessionID, rootID).Scan(&projection)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return projection, err
}

func (s *Store) RefreshSessionProjection(ctx context.Context, rootID, sessionID string, projection json.RawMessage) error {
	tag, err := s.db.Exec(ctx, `UPDATE sessions SET projection=$3 WHERE id=$1 AND root_id=$2 AND state='ready'`, sessionID, rootID, projection)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("session projection is not ready or owned")
	}
	return nil
}
func (s *Store) BindFork(ctx context.Context, rootID, sessionID, parentID string, projection json.RawMessage) error {
	if parentID == "" {
		return errors.New("fork parent is required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&state); err != nil {
		return err
	}
	if state != "active" {
		return fmt.Errorf("session root is fenced in %s", state)
	}
	_, err = tx.Exec(ctx, `INSERT INTO sessions(id,root_id,parent_id,state,projection) SELECT $1,$2,$3,'ready',$4 WHERE EXISTS(SELECT 1 FROM sessions WHERE id=$3 AND root_id=$2 AND state='ready') ON CONFLICT(id) DO NOTHING`, sessionID, rootID, parentID, projection)
	if err != nil {
		return err
	}
	var owner, parent string
	if err = tx.QueryRow(ctx, `SELECT root_id,COALESCE(parent_id,'') FROM sessions WHERE id=$1`, sessionID).Scan(&owner, &parent); err != nil {
		return err
	}
	if owner != rootID || parent != parentID {
		return errors.New("fork ID belongs to another session or parent")
	}
	return tx.Commit(ctx)
}

func (s *Store) ResolveResource(ctx context.Context, kind, id string) (Root, string, error) {
	var r Root
	var generation string
	err := s.db.QueryRow(ctx, `SELECT r.id,r.source,r.project,COALESCE(r.directory,''),COALESCE(r.native_root,''),r.state,r.phase,r.claim_uid,r.sandbox_uid,r.generation,r.idle_since,r.observed_at,x.generation FROM resources x JOIN roots r ON r.id=x.root_id WHERE x.kind=$1 AND x.id=$2 AND r.phase='prepared' AND r.state NOT IN ('expiring','expired')`, kind, id).Scan(&r.ID, &r.Source, &r.Project, &r.Directory, &r.NativeRoot, &r.State, &r.Phase, &r.ClaimUID, &r.SandboxUID, &r.Generation, &r.IdleSince, &r.ObservedAt, &generation)
	return r, generation, err
}

func (s *Store) RequestSessionDelete(ctx context.Context, rootID, sessionID, path string) (Operation, error) {
	id, err := randomID()
	if err != nil {
		return Operation{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback(ctx)
	var rootState string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootState); err != nil {
		return Operation{}, err
	}
	if rootState != "active" && rootState != "parked" && rootState != "suspending" {
		return Operation{}, errors.New("session root is expiring")
	}
	var state, createState string
	if err = tx.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1 AND root_id=$2 FOR UPDATE`, sessionID, rootID).Scan(&state); err != nil {
		return Operation{}, err
	}
	if state == "deleted" || state == "retired" {
		return Operation{}, pgx.ErrNoRows
	}
	localCancel := false
	if state == "creating" {
		err = tx.QueryRow(ctx, `SELECT state FROM operations WHERE id=$1 AND root_id=$2 AND kind='create' FOR UPDATE`, "create-"+sessionID, rootID).Scan(&createState)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Operation{}, err
		}
		if err == nil && createState == "queued" {
			var hasChildren bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE root_id=$1 AND parent_id=$2)`, rootID, sessionID).Scan(&hasChildren); err != nil {
				return Operation{}, err
			}
			localCancel = !hasChildren
		}
	}
	if !localCancel {
		if _, err = tx.Exec(ctx, `UPDATE sessions SET delete_pending=true WHERE id=$1 AND root_id=$2`, sessionID, rootID); err != nil {
			return Operation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE operations SET state=CASE WHEN state='queued' THEN 'done' ELSE 'uncertain' END,lease_until=NULL WHERE id=$1 AND kind='create' AND state IN ('queued','running')`, "create-"+sessionID); err != nil {
			return Operation{}, err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,request_key,native_id,method,path,payload) VALUES($1,$2,'delete',$3,$4,$3,'DELETE',$5,'{}') ON CONFLICT(root_id,request_key) WHERE request_key IS NOT NULL DO NOTHING`, id, rootID, sessionID, "delete-"+sessionID, path)
	if err != nil {
		return Operation{}, err
	}
	if localCancel {
		if _, err = tx.Exec(ctx, `UPDATE operations SET state='done',lease_until=NULL WHERE id=$1 AND root_id=$2 AND kind='create' AND state='queued'`, "create-"+sessionID, rootID); err != nil {
			return Operation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE sessions SET state='deleted',delete_pending=false WHERE id=$1 AND root_id=$2 AND state='creating'`, sessionID, rootID); err != nil {
			return Operation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE operations SET state='done',status=204,lease_until=NULL WHERE root_id=$1 AND kind='delete' AND subject=$2 AND request_key=$3`, rootID, sessionID, "delete-"+sessionID); err != nil {
			return Operation{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE roots SET delete_confirmed=true WHERE id=$1`, rootID); err != nil {
			return Operation{}, err
		}
	}
	op, err := scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE root_id=$1 AND request_key=$2 FOR UPDATE`, rootID, "delete-"+sessionID))
	if err != nil {
		return Operation{}, err
	}
	if op.Subject != sessionID || op.Path != path {
		return Operation{}, ErrMutationConflict
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1 WHERE id=$1`, rootID); err != nil {
		return Operation{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Operation{}, err
	}
	return op, nil
}
func (s *Store) SessionDeleteOperation(ctx context.Context, rootID, sessionID string) (Operation, error) {
	return scanOperation(s.db.QueryRow(ctx, `SELECT `+operationColumns+`
		FROM operations WHERE root_id=$1 AND kind='delete' AND subject=$2 AND request_key=$3`,
		rootID, sessionID, "delete-"+sessionID))
}
func (s *Store) ResolveSessionForDelete(ctx context.Context, id string) (Root, error) {
	var rootID string
	err := s.db.QueryRow(ctx, `SELECT root_id FROM sessions WHERE id=$1 AND state NOT IN ('retired','deleted')`, id).Scan(&rootID)
	if err != nil {
		return Root{}, err
	}
	return s.Root(ctx, rootID)
}
