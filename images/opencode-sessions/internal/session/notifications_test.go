package session

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestPromptNotificationCompletionOwnershipAndRestartTombstone(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	root, err := s.Admit(ctx, "https://example.invalid/source", "notifications")
	if err != nil { t.Fatal(err) }
	const sessionID, promptID = "ses_notification", "msg_notification"
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(id,root_id,state) VALUES($1,$2,'ready')`, sessionID, root.ID); err != nil { t.Fatal(err) }
	callback := "https://opencode-notify-relay.anomalyco.workers.dev/v2/notify/capability"
	if _, err = s.db.Exec(ctx, `INSERT INTO operations(id,root_id,kind,subject,native_id,state,notification_binding) VALUES('notify-prompt',$1,'prompt',$2,$3,'accepted',$4)`, root.ID, sessionID, promptID, callback); err != nil { t.Fatal(err) }
	if err = s.RecordPromptCompletion(ctx, "another-root", sessionID, promptID, "succeeded"); !errors.Is(err, pgx.ErrNoRows) { t.Fatalf("foreign completion error = %v", err) }
	if err = s.RecordPromptCompletion(ctx, root.ID, sessionID, promptID, "succeeded"); err != nil { t.Fatal(err) }
	if err = s.RecordPromptCompletion(ctx, root.ID, sessionID, "another-prompt", "failed"); !errors.Is(err, pgx.ErrNoRows) { t.Fatalf("unmatched prompt completion error = %v", err) }
	claimed, err := s.ClaimPromptNotification(ctx, root.ID, sessionID, promptID)
	if err != nil || claimed.CallbackURL != callback || claimed.SessionID != sessionID || claimed.NativeID != promptID || claimed.Outcome != "succeeded" { t.Fatalf("claimed notification %#v, %v", claimed, err) }
	// A new Store models coordinator restart; the claim tombstone survives in PostgreSQL.
	restarted := New(s.db)
	if _, err = restarted.ClaimPromptNotification(ctx, root.ID, sessionID, promptID); !errors.Is(err, ErrNoNotification) { t.Fatalf("duplicate delivery claim after restart: %v", err) }
}
