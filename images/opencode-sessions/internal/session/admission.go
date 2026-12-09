package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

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
	if rootState != "active" || phase != "prepared" {
		return "", "", fmt.Errorf("session root is not prepared and active (%s/%s)", rootState, phase)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO sessions(id,root_id,parent_id,state) VALUES($1,$2,NULLIF($3,''),'creating') ON CONFLICT(id) DO NOTHING`, sessionID, rootID, parentID)
	if err != nil {
		return "", "", err
	}
	if tag.RowsAffected() == 0 {
		var foundRoot, foundParent, state string
		if err = tx.QueryRow(ctx, `SELECT root_id,COALESCE(parent_id,''),state FROM sessions WHERE id=$1`, sessionID).Scan(&foundRoot, &foundParent, &state); err != nil {
			return "", "", err
		}
		if foundRoot != rootID || foundParent != parentID {
			return "", "", errors.New("session ID already belongs to another root or parent")
		}
		if state == "deleted" || state == "retired" || state == "failed" {
			return "", "", errors.New("session ID is retired")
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
			return "", "", errors.New("root already has a different first session")
		}
	}
	operationID := "create-" + sessionID
	_, err = tx.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,payload) VALUES($1,$2,'create',$3,$4::jsonb) ON CONFLICT(id) DO NOTHING`, operationID, rootID, sessionID, string(payload))
	if err != nil {
		return "", "", err
	}
	var opRoot, opKind string
	var samePayload bool
	if err = tx.QueryRow(ctx, `SELECT root_id,kind,payload=$2::jsonb FROM operations WHERE id=$1`, operationID, string(payload)).Scan(&opRoot, &opKind, &samePayload); err != nil {
		return "", "", err
	}
	if opRoot != rootID || opKind != "create" || !samePayload {
		return "", "", errors.New("session ID create payload conflicts with its durable reservation")
	}
	if err = tx.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1`, sessionID).Scan(&phase); err != nil {
		return "", "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return "", "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", "", err
	}
	return operationID, phase, nil
}

// RetireSession fences a pending create before forwarding a DELETE to the worker.
func (s *Store) RetireSession(ctx context.Context, rootID, sessionID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rootState string
	if err = tx.QueryRow(ctx, `SELECT state FROM roots WHERE id=$1 FOR UPDATE`, rootID).Scan(&rootState); err != nil {
		return err
	}
	if rootState != "active" && rootState != "suspending" && rootState != "parked" {
		return errors.New("session root is expiring")
	}
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM sessions WHERE id=$1 AND root_id=$2 FOR UPDATE`, sessionID, rootID).Scan(&state); err != nil {
		return err
	}
	if state == "deleted" || state == "retired" {
		return nil
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET state='deleted' WHERE id=$1 AND root_id=$2`, sessionID, rootID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE root_heads SET state='retired' WHERE root_id=$1 AND session_id=$2`, rootID, sessionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='uncertain',lease_until=NULL WHERE id=$1 AND kind='create' AND state IN ('queued','running')`, "create-"+sessionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=NULL,updated_at=clock_timestamp() WHERE id=$1`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompleteCreate(ctx context.Context, rootID, sessionID string, status int) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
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
	if _, err = tx.Exec(ctx, `UPDATE roots SET idle_since=clock_timestamp(),observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1 AND state='active' AND NOT EXISTS(SELECT 1 FROM operations WHERE root_id=$1 AND state IN ('queued','running','uncertain'))`, rootID); err != nil {
		return err
	}
	return tx.Commit(ctx)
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
