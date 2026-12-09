package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// CatalogPublication is a durable desired state for one worker-owned native session.
type CatalogPublication struct {
	SessionID, Token, ParentID, ParentOwnershipToken string
	// RootID and Source come from the owning root, not from the native projection.
	RootID, Source string
	Projection json.RawMessage
	Deleted, Published bool
}

// SessionRoute resolves worker ownership and its lifecycle in one snapshot. ErrNoRows means unmapped.
func (s *Store) SessionRoute(ctx context.Context, id string) (Root, string, bool, error) {
	var root Root
	var state string
	var deletePending bool
	err := s.db.QueryRow(ctx, `SELECT r.id,r.source,r.project,COALESCE(r.directory,''),COALESCE(r.native_root,''),r.state,r.phase,r.claim_uid,r.sandbox_uid,r.generation,r.idle_since,r.observed_at,s.state,s.delete_pending
		FROM sessions s JOIN roots r ON r.id=s.root_id WHERE s.id=$1`, id).Scan(&root.ID, &root.Source, &root.Project, &root.Directory, &root.NativeRoot, &root.State, &root.Phase, &root.ClaimUID, &root.SandboxUID, &root.Generation, &root.IdleSince, &root.ObservedAt, &state, &deletePending)
	return root, state, deletePending, err
}

// CatalogToken returns the durable ownership token for a mapped worker session.
func (s *Store) CatalogToken(ctx context.Context, id string) (string, error) {
	var token string
	err := s.db.QueryRow(ctx, `SELECT COALESCE(catalog_token::text,'') FROM sessions WHERE id=$1`, id).Scan(&token)
	return token, err
}

// PublishCatalog serializes a live-session publication with any mutation of its desired state.
// The callback must verify Token against the native session before modifying it.
func (s *Store) PublishCatalog(ctx context.Context, id string, publish func(context.Context, CatalogPublication) error) (bool, error) {
	return s.publishCatalogRow(ctx, id, publish, false, false, false)
}

// PublishSessionTombstone reconciles a mapped session's durable deletion without waking its worker.
// A successful callback confirms the tombstone; later bounded sweeps repeat it for late native writes.
func (s *Store) PublishSessionTombstone(ctx context.Context, id string, publish func(context.Context, CatalogPublication) error) error {
	published, err := s.publishCatalogRow(ctx,id,publish,true,true,false)
	if err != nil { return err }
	if !published { return pgx.ErrNoRows }
	return nil
}

func (s *Store) publishCatalogRow(ctx context.Context, id string, publish func(context.Context, CatalogPublication) error, tombstone, tombstoneOnly, pendingOnly bool) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil { return false, err }
	defer tx.Rollback(ctx)
	var p CatalogPublication
	var token, parentToken *string
	var state, rootState string
	var deletePending, due bool
	err = tx.QueryRow(ctx, `SELECT s.id,r.id,r.source,s.catalog_token::text,COALESCE(s.parent_id,''),s.projection,s.state,s.delete_pending,s.catalog_published,r.state,parent.catalog_token::text,COALESCE(s.catalog_due<=clock_timestamp(),false)
		FROM sessions s JOIN roots r ON r.id=s.root_id LEFT JOIN sessions parent ON parent.id=s.parent_id
		WHERE s.id=$1 FOR UPDATE OF s`, id).Scan(&p.SessionID,&p.RootID,&p.Source,&token,&p.ParentID,&p.Projection,&state,&deletePending,&p.Published,&rootState,&parentToken,&due)
	if errors.Is(err, pgx.ErrNoRows) { return false, nil }
	if err != nil { return false, err }
	if publish == nil { return false, errors.New("catalog publication callback is required") }
	if pendingOnly && !due { return false, nil }
	if token == nil || *token == "" { return false, nil }
	p.Token = *token
	p.ParentOwnershipToken = ""
	if parentToken != nil { p.ParentOwnershipToken = *parentToken }
	p.Deleted = state == "deleted" || state == "retired" || rootState == "expiring" || rootState == "expired"
	if p.Deleted {
		if !tombstone { return false, nil }
	} else if tombstoneOnly || state != "ready" || deletePending || rootState == "expiring" || rootState == "expired" || publish == nil {
		return false, nil
	}
	if p.Deleted { p.Projection = nil }
	if err = publish(ctx,p); err != nil {
		if e := deferCatalogFailure(ctx, tx, p.SessionID); e != nil { return false, errors.Join(err,e) }
		if e := tx.Commit(ctx); e != nil { return false, errors.Join(err,e) }
		return true, err
	}
	if p.Deleted {
		_, err = tx.Exec(ctx, `UPDATE sessions SET catalog_published=true,catalog_recheck=true,catalog_failures=0,catalog_due=clock_timestamp()+interval '10 minutes' WHERE id=$1 AND catalog_token=$2`, id,p.Token)
	} else {
		_, err = tx.Exec(ctx, `UPDATE sessions SET catalog_published=true,catalog_recheck=false,catalog_failures=0,catalog_due=NULL WHERE id=$1 AND catalog_token=$2`, id,p.Token)
	}
	if err != nil { return false, err }
	if err = tx.Commit(ctx); err != nil { return false, err }
	return true,nil
}

// PublishPendingCatalog reconciles at most limit rows. Callback failures are deferred durably;
// other rows continue. Live parents precede children, and deleted children precede parents.
func (s *Store) PublishPendingCatalog(ctx context.Context, limit int, publish func(context.Context, CatalogPublication) error) error {
	if limit < 1 { return nil }
	if limit > 100 { limit = 100 }
	rows, err := s.db.Query(ctx, `WITH RECURSIVE depth(id,level) AS (
		SELECT id,0 FROM sessions WHERE parent_id IS NULL
		UNION ALL SELECT child.id,depth.level+1 FROM sessions child JOIN depth ON child.parent_id=depth.id
	), due AS (
		SELECT s.id,COALESCE(depth.level,0) AS level,(s.catalog_recheck OR s.state IN ('deleted','retired') OR r.state IN ('expiring','expired')) AS removing
		FROM sessions s JOIN roots r ON r.id=s.root_id LEFT JOIN depth ON depth.id=s.id
		WHERE s.catalog_due<=clock_timestamp() AND s.catalog_token IS NOT NULL
		AND (s.catalog_recheck OR (s.state='ready' AND NOT s.delete_pending AND r.state NOT IN ('expiring','expired')
			AND (s.parent_id IS NULL OR EXISTS(SELECT 1 FROM sessions p WHERE p.id=s.parent_id AND p.state='ready' AND p.catalog_published AND NOT p.delete_pending))))
		AND (s.state IN ('deleted','retired') OR r.state IN ('expiring','expired') OR NOT EXISTS(
			SELECT 1 FROM sessions c WHERE c.parent_id=s.id AND c.root_id=s.root_id AND c.catalog_token IS NOT NULL AND c.catalog_recheck AND c.catalog_due<=clock_timestamp()))
	)
	SELECT id FROM due ORDER BY removing DESC,CASE WHEN removing THEN level END DESC,CASE WHEN NOT removing THEN level END ASC,id LIMIT $1`, limit)
	if err != nil { return err }
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err=rows.Scan(&id);err!=nil{return err}
		ids=append(ids,id)
	}
	if err=rows.Err();err!=nil{return err}
	rows.Close()
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil { return errors.Join(append(errs,err)...)}
		_, err := s.publishCatalogRow(ctx,id,publish,true,false,true)
		if err != nil { errs=append(errs,fmt.Errorf("publish catalog session %s: %w",id,err)) }
	}
	return errors.Join(errs...)
}

func deferCatalogFailure(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE sessions SET catalog_failures=LEAST(catalog_failures+1,10),catalog_due=clock_timestamp()+LEAST(interval '1 hour', interval '1 second'*power(2,LEAST(catalog_failures,10))::double precision) WHERE id=$1`,id)
	return err
}

func retireCatalogTree(ctx context.Context, tx pgx.Tx, rootID, sessionID string) error {
	if _, err := tx.Exec(ctx, `WITH RECURSIVE tree(id) AS (
		SELECT id FROM sessions WHERE id=$1 AND root_id=$2
		UNION SELECT child.id FROM sessions child JOIN tree parent ON child.parent_id=parent.id WHERE child.root_id=$2
	) UPDATE sessions s SET state='deleted',delete_pending=false FROM tree WHERE s.id=tree.id`,sessionID,rootID); err != nil { return err }
	_, err := tx.Exec(ctx, `UPDATE root_heads SET state='retired' WHERE root_id=$1 AND session_id IN (SELECT id FROM sessions WHERE root_id=$1 AND state='deleted')`,rootID)
	return err
}

// RetrySessionPatch releases a failed-snapshot successful PATCH for safe native replay.
func (s *Store) RetrySessionPatch(ctx context.Context, op Operation) error {
	if op.Kind != "mutation" || op.Method != "PATCH" { return errors.New("only session PATCH mutations can be retried") }
	tag, err := s.db.Exec(ctx, `UPDATE operations SET state='queued',lease_until=NULL WHERE id=$1 AND attempt=$2 AND generation=$3 AND kind='mutation' AND method='PATCH' AND state='running'`,op.ID,op.Attempt,op.Generation)
	if err != nil { return err }
	if tag.RowsAffected()!=1 { return errors.New("stale session PATCH retry") }
	return nil
}
