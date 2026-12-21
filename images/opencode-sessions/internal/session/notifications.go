package session

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

var ErrNoNotification = errors.New("no notification delivery is eligible")

// NotificationDelivery is a one-time, durable delivery claim. Claiming before network I/O
// deliberately prefers a possible lost alert over sending the same alert twice after a crash.
type NotificationDelivery struct {
	OperationID, CallbackURL, SessionID, NativeID, Outcome string
}

// RecordPromptCompletion accepts only a terminal marker observed for an accepted,
// owned prompt. Repeated reconciliations are idempotent and cannot change its outcome.
func (s *Store) RecordPromptCompletion(ctx context.Context, rootID, sessionID, nativeID, outcome string) error {
	if outcome != "succeeded" && outcome != "failed" && outcome != "interrupted" {
		return errors.New("invalid notification outcome")
	}
	tag, err := s.db.Exec(ctx, `UPDATE operations o SET state='done',notification_outcome=$4,lease_until=NULL
		FROM roots r,sessions sn WHERE o.root_id=$1 AND o.subject=$2 AND o.native_id=$3
		AND o.kind='prompt' AND o.state IN ('accepted','done') AND o.notification_binding IS NOT NULL
		AND (o.notification_outcome IS NULL OR o.notification_outcome=$4) AND o.notification_claimed_at IS NULL
		AND r.id=o.root_id AND r.state='active' AND sn.id=o.subject AND sn.root_id=o.root_id AND sn.state='ready'`, rootID, sessionID, nativeID, outcome)
	return errOrRows(tag.RowsAffected(), err, "prompt notification completion was not eligible")
}

// ClaimPromptNotification atomically tombstones an eligible delivery before the relay is called.
func (s *Store) ClaimPromptNotification(ctx context.Context, rootID, sessionID, nativeID string) (NotificationDelivery, error) {
	var result NotificationDelivery
	err := s.db.QueryRow(ctx, `UPDATE operations o SET notification_claimed_at=clock_timestamp()
		FROM roots r,sessions sn WHERE o.root_id=$1 AND o.subject=$2 AND o.native_id=$3
		AND o.kind='prompt' AND o.state='done' AND o.notification_binding IS NOT NULL
		AND o.notification_outcome IS NOT NULL AND o.notification_claimed_at IS NULL
		AND r.id=o.root_id AND r.state='active' AND sn.id=o.subject AND sn.root_id=o.root_id AND sn.state='ready'
		RETURNING o.id,o.notification_binding,o.subject,o.native_id,o.notification_outcome`, rootID, sessionID, nativeID).
		Scan(&result.OperationID, &result.CallbackURL, &result.SessionID, &result.NativeID, &result.Outcome)
	if errors.Is(err, pgx.ErrNoRows) { return result, ErrNoNotification }
	return result, err
}

func errOrRows(rows int64, err error, noRows string) error {
	if err != nil {
		return err
	}
	if rows == 0 {
		return pgx.ErrNoRows
	}
	if rows != 1 {
		return errors.New(noRows)
	}
	return nil
}
