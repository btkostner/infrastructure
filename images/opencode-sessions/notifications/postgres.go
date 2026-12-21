package notifications

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

type registryStateStore interface {
	withLock(func(*registryState) error) error
}

type postgresRegistryState struct{ db *pgxpool.Pool }

// OpenPostgresRegistry stores all phone keys in the coordinator's durable database.
func OpenPostgresRegistry(db *pgxpool.Pool) (*Registry, error) {
	if db == nil {
		return nil, errors.New("notification database is required")
	}
	return &Registry{state: postgresRegistryState{db: db}}, nil
}

func (s postgresRegistryState) withLock(fn func(*registryState) error) error {
	ctx := context.Background()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	if err = tx.QueryRow(ctx, `SELECT state FROM notification_registry WHERE singleton=true FOR UPDATE`).Scan(&raw); err != nil {
		return err
	}
	var state registryState
	decErr := json.Unmarshal(raw, &state)
	if decErr != nil { return errors.New("corrupt notification registry state") }
	if err = validateRegistryState(&state); err != nil { return err }
	if err = fn(&state); err != nil {
		return err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE notification_registry SET state=$1 WHERE singleton=true`, encoded); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

var _ registryStateStore = postgresRegistryState{}
