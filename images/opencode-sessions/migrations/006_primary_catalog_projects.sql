CREATE TABLE IF NOT EXISTS session_schema_migrations (
 name text PRIMARY KEY,
 applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM session_schema_migrations WHERE name='006_primary_catalog_projects') THEN
  RETURN;
 END IF;

 -- Reconcile acknowledged sessions from roots backed by canonical native worktrees.
 -- Do not overwrite pending retries, tombstones, or snapshots not proven to belong to this root.
 UPDATE sessions s SET catalog_due=clock_timestamp()
 FROM roots r
 WHERE s.root_id=r.id
   AND r.state NOT IN ('expiring','expired')
   AND r.source<>''
   AND s.state='ready'
   AND NOT s.delete_pending
   AND s.catalog_token IS NOT NULL
   AND s.catalog_published
   AND NOT s.catalog_recheck
   AND s.catalog_due IS NULL
   AND jsonb_typeof(s.projection)='object'
   AND s.projection#>>'{data,id}'=s.id
   AND s.projection#>>'{data,location,directory}'='/data/worktrees/'||r.id||'/'||r.id;

 INSERT INTO session_schema_migrations(name) VALUES('006_primary_catalog_projects') ON CONFLICT(name) DO NOTHING;
END
$migration$;
