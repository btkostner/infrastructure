package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

var (
	ErrSessionCreateGone      = errors.New("session creation was retired")
	ErrSessionCreateUncertain = errors.New("session creation result is uncertain")
	ErrSessionWorktreeFailed  = errors.New("session worktree preparation failed")
)

// AdmitSessionCreate reserves an isolated root and its first session together.
// The session row remains the identity tombstone even after the root expires.
func (s *Store) AdmitSessionCreate(ctx context.Context, source, directory, sessionID string, payload []byte) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Serialize attempts that would otherwise both see no session and reserve a root.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('direct-session:' || $1::text, 0))`, sessionID); err != nil {
		return err
	}
	var rootID, state, reservedSource, reservedDirectory string
	err = tx.QueryRow(ctx, `SELECT r.id,r.state,r.source,COALESCE(p.payload->>'from','')
		FROM sessions s JOIN roots r ON r.id=s.root_id
		LEFT JOIN operations p ON p.id='prepare-'||r.id AND p.payload->>'sessionID'=s.id
		WHERE s.id=$1 FOR UPDATE OF r`, sessionID).Scan(&rootID, &state, &reservedSource, &reservedDirectory)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		rootID, err = randomID()
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO roots(id,source,project) VALUES($1,$2,$3)`, rootID, source, directory); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload)
			VALUES('prepare-'||$1,$1,'prepare',$1,jsonb_build_object('from',$2::text,'sessionID',$3::text))`,
			rootID, directory, sessionID); err != nil {
			return err
		}
	case err != nil:
		return err
	case state == "expiring" || state == "expired":
		return ErrSessionCreateGone
	case reservedSource != source || reservedDirectory != directory:
		return ErrMutationConflict
	}
	if _, _, err = reserveSessionCreate(ctx, tx, rootID, sessionID, "", payload); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReserveSessionCreate commits client identity and pending demand before the native POST.
func (s *Store) ReserveSessionCreate(ctx context.Context, rootID, sessionID, parentID string, payload []byte) (string, string, error) {
	if sessionID == "" {
		return "", "", errors.New("session ID is required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback(ctx)
	var rootState, phase string
	if err = tx.QueryRow(ctx, `SELECT state,phase FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootState, &phase); err != nil {
		return "", "", err
	}
	if rootState == "expiring" || rootState == "expired" {
		return "", "", ErrSessionCreateGone
	}
	if rootState != "active" || phase != "prepared" {
		return "", "", fmt.Errorf("%w: session root is not prepared and active (%s/%s)", ErrMutationConflict, rootState, phase)
	}
	operationID, state, err := reserveSessionCreate(ctx, tx, rootID, sessionID, parentID, payload)
	if err != nil {
		return "", "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", "", err
	}
	return operationID, state, nil
}

// reserveSessionCreate runs under the root row lock (or the root's inserting transaction).
func reserveSessionCreate(ctx context.Context, tx pgx.Tx, rootID, sessionID, parentID string, payload []byte) (string, string, error) {
	if parentID != "" {
		var available bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=$1 AND root_id=$2 AND state IN ('creating','ready') AND NOT delete_pending)`,
			parentID, rootID).Scan(&available); err != nil {
			return "", "", err
		}
		if !available {
			return "", "", fmt.Errorf("%w: parent session is unavailable", ErrMutationConflict)
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO sessions(id,root_id,parent_id,state) VALUES($1,$2,NULLIF($3,''),'creating') ON CONFLICT(id) DO NOTHING`, sessionID, rootID, parentID)
	if err != nil {
		return "", "", err
	}
	state := "creating"
	if tag.RowsAffected() == 0 {
		var foundRoot, foundParent string
		var deleting bool
		if err = tx.QueryRow(ctx, `SELECT root_id,COALESCE(parent_id,''),state,delete_pending FROM sessions WHERE id=$1`, sessionID).Scan(&foundRoot, &foundParent, &state, &deleting); err != nil {
			return "", "", err
		}
		if foundRoot != rootID || foundParent != parentID {
			return "", "", fmt.Errorf("%w: session ID already belongs to another root or parent", ErrMutationConflict)
		}
		if deleting || state == "deleted" || state == "retired" {
			return "", "", ErrSessionCreateGone
		}
	}
	if parentID == "" {
		_, err = tx.Exec(ctx, `INSERT INTO root_heads(root_id,session_id,state) VALUES($1,$2,'creating') ON CONFLICT(root_id) DO NOTHING`, rootID, sessionID)
		if err != nil {
			return "", "", err
		}
		var headID, headState string
		if err = tx.QueryRow(ctx, `SELECT session_id,state FROM root_heads WHERE root_id=$1 FOR UPDATE`, rootID).Scan(&headID, &headState); err != nil {
			return "", "", err
		}
		if headID != sessionID && headState == "retired" {
			if _, err = tx.Exec(ctx, `UPDATE root_heads SET session_id=$2,state='creating' WHERE root_id=$1 AND state='retired'`, rootID, sessionID); err != nil {
				return "", "", err
			}
			headID = sessionID
			headState = "creating"
		}
		if headID != sessionID || headState == "retired" {
			return "", "", fmt.Errorf("%w: root already has a different first session", ErrMutationConflict)
		}
	}
	operationID := "create-" + sessionID
	_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,request_key,native_id,method,path,content_type,body,payload) VALUES($1,$2,'create',$3,$4,$3,'POST','/api/session','application/json',$5::bytea,$6::jsonb) ON CONFLICT(id) DO NOTHING`, operationID, rootID, sessionID, operationID, payload, string(payload))
	if err != nil {
		return "", "", err
	}
	var opRoot, opKind string
	var samePayload bool
	if err = tx.QueryRow(ctx, `SELECT root_id,kind,(payload-'location')=($2::jsonb-'location') FROM operations WHERE id=$1`, operationID, string(payload)).Scan(&opRoot, &opKind, &samePayload); err != nil {
		return "", "", err
	}
	if opRoot != rootID || opKind != "create" || !samePayload {
		return "", "", fmt.Errorf("%w: session ID create payload conflicts with its durable reservation", ErrMutationConflict)
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return "", "", err
	}
	return operationID, state, nil
}

// RetireSession fences a pending create before forwarding a DELETE to the worker.
func (s *Store) RetireSession(ctx context.Context, rootID, sessionID string) error {
	_, err := s.RequestSessionDelete(ctx, rootID, sessionID, "/api/session/"+sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (s *Store) CompleteCreate(ctx context.Context, rootID, sessionID string, status int) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootState string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootState); err != nil {
		return err
	}
	if rootState != "active" {
		return errors.New("session root is not active")
	}
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1 AND root_id=$2 FOR UPDATE`, sessionID, rootID).Scan(&state); err != nil {
		return err
	}
	if state != "ready" && state != "deleted" && state != "retired" {
		return errors.New("create result has no durable session binding")
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='done',status=$2,lease_until=NULL WHERE id=$1 AND kind='create' AND state IN ('queued','running','uncertain')`, "create-"+sessionID, status); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE root_heads SET state='ready' WHERE root_id=$1 AND session_id=$2 AND state='creating'`, rootID, sessionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,observed_at=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1 AND state='active'`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ObserveSessionCreate commits the worker response and routable session binding atomically.
func (s *Store) ObserveSessionCreate(ctx context.Context, op Operation, parentID, directory string, status int, body []byte, contentType string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootState, generation, expectedDirectory string
	if err = tx.QueryRow(ctx, `SELECT state,generation,COALESCE(directory,'') FROM roots WHERE id=$1 FOR UPDATE`, op.RootID).
		Scan(&rootState, &generation, &expectedDirectory); err != nil {
		return err
	}
	if rootState != "active" || generation != op.Generation || directory != expectedDirectory {
		return errors.New("session create result is outside its worker or directory fence")
	}
	var state string
	var deleting bool
	if err = tx.QueryRow(ctx, `SELECT state,delete_pending FROM sessions WHERE id=$1 AND root_id=$2 AND parent_id IS NOT DISTINCT FROM NULLIF($3,'')`,
		op.Subject, op.RootID, parentID).Scan(&state, &deleting); err != nil {
		return err
	}
	if deleting || state == "deleted" || state == "retired" {
		return nil // The delete operation owns the session now.
	}
	tag, err := tx.Exec(ctx, `UPDATE operations SET state='done',status=$4,result=$5,result_content_type=$6,lease_until=NULL
		WHERE id=$1 AND attempt=$2 AND generation=$3 AND kind='create' AND state='running'`, op.ID, op.Attempt, op.Generation, status, body, contentType)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 || state != "creating" {
		return errors.New("stale session create acknowledgement")
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET state='ready',projection=$2 WHERE id=$1`, op.Subject, json.RawMessage(body)); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE root_heads SET state='ready' WHERE root_id=$1 AND session_id=$2 AND state='creating'`, op.RootID, op.Subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,observed_at=NULL,activity_version=activity_version+1,updated_at=clock_timestamp() WHERE id=$1`, op.RootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SessionCreateResult returns a completed native response, or a zero status while pending.
func (s *Store) SessionCreateResult(ctx context.Context, sessionID string) (int, []byte, string, error) {
	var rootState, phase, state, operationState, contentType string
	var deleting bool
	var status int
	var body []byte
	err := s.db.QueryRow(ctx, `SELECT r.state,r.phase,s.state,s.delete_pending,COALESCE(o.state,''),
		COALESCE(o.status,0),COALESCE(o.result,convert_to(s.projection::text,'UTF8')),
		COALESCE(NULLIF(o.result_content_type,''),'application/json')
		FROM sessions s JOIN roots r ON r.id=s.root_id LEFT JOIN operations o ON o.id='create-'||s.id
		WHERE s.id=$1`, sessionID).
		Scan(&rootState, &phase, &state, &deleting, &operationState, &status, &body, &contentType)
	switch {
	case err != nil:
		return 0, nil, "", err
	case rootState == "expired" || rootState == "expiring" || deleting || state == "deleted" || state == "retired":
		return 0, nil, "", ErrSessionCreateGone
	case phase == "failed":
		return 0, nil, "", ErrSessionWorktreeFailed
	case operationState == "uncertain":
		return 0, nil, "", ErrSessionCreateUncertain
	}
	return status, body, contentType, nil
}

func (s *Store) SessionRetired(ctx context.Context, rootID, sessionID string) (bool, error) {
	var state string
	err := s.db.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1 AND root_id=$2`, sessionID, rootID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if err != nil {
		return false, err
	}
	return state == "deleted" || state == "retired", nil
}

type SessionStartup struct {
	SessionState, RootState, RootPhase, Generation, OperationState string
	OperationStatus                                                int
	DeletePending                                                  bool
}

// SessionStartup returns the durable session and worker state in one snapshot.
func (s *Store) SessionStartup(ctx context.Context, sessionID string) (SessionStartup, error) {
	var startup SessionStartup
	err := s.db.QueryRow(ctx, `SELECT s.state,r.state,r.phase,r.generation,COALESCE(o.state,''),COALESCE(o.status,0),s.delete_pending
		FROM sessions s JOIN roots r ON r.id=s.root_id LEFT JOIN operations o ON o.id='create-'||s.id
		WHERE s.id=$1`, sessionID).Scan(&startup.SessionState, &startup.RootState, &startup.RootPhase, &startup.Generation, &startup.OperationState, &startup.OperationStatus, &startup.DeletePending)
	return startup, err
}
