CREATE TABLE IF NOT EXISTS roots (
 id text PRIMARY KEY,
 source text NOT NULL,
 project text NOT NULL,
 directory text UNIQUE,
 native_root text UNIQUE,
 state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'suspending', 'parked', 'expiring', 'expired')),
 phase text NOT NULL DEFAULT 'preparing' CHECK (phase IN ('preparing', 'prepared', 'failed')),
 claim_uid text NOT NULL DEFAULT '',
 sandbox_uid text NOT NULL DEFAULT '',
 generation text NOT NULL DEFAULT '',
 idle_since timestamptz,
 observed_at timestamptz,
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS sessions (
 id text PRIMARY KEY,
 root_id text NOT NULL REFERENCES roots(id),
 parent_id text REFERENCES sessions(id),
 state text NOT NULL CHECK (state IN ('creating', 'ready', 'failed', 'deleted', 'retired')),
 projection jsonb
);
CREATE INDEX IF NOT EXISTS sessions_root ON sessions(root_id);

CREATE TABLE IF NOT EXISTS root_heads (
 root_id text PRIMARY KEY REFERENCES roots(id),
 session_id text NOT NULL UNIQUE REFERENCES sessions(id),
 state text NOT NULL CHECK (state IN ('creating', 'ready', 'retired'))
);

CREATE TABLE IF NOT EXISTS operations (
 id text PRIMARY KEY,
 root_id text NOT NULL REFERENCES roots(id),
 kind text NOT NULL CHECK (kind IN ('prepare', 'create', 'prompt', 'fork')),
 subject text NOT NULL,
 payload jsonb,
 state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'done', 'uncertain')),
 attempt text NOT NULL DEFAULT '',
 generation text NOT NULL DEFAULT '',
 lease_until timestamptz,
 status integer,
 result jsonb,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS operations_pending ON operations(root_id, created_at) WHERE state IN ('queued', 'running', 'uncertain');

CREATE TABLE IF NOT EXISTS leases (
 id text PRIMARY KEY,
 root_id text NOT NULL REFERENCES roots(id),
 until_at timestamptz NOT NULL,
 activity boolean NOT NULL
);
CREATE INDEX IF NOT EXISTS leases_root ON leases(root_id, until_at);

CREATE TABLE IF NOT EXISTS resources (
 kind text NOT NULL,
 id text NOT NULL,
 root_id text NOT NULL REFERENCES roots(id),
 generation text NOT NULL DEFAULT '',
 PRIMARY KEY (kind, id)
);
