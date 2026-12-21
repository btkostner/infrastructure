DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'sessions'::regclass AND attname = 'catalog_token' AND NOT attisdropped) THEN
  RETURN;
 END IF;

 ALTER TABLE sessions ADD COLUMN catalog_token uuid,
                      ADD COLUMN catalog_due timestamptz,
                      ADD COLUMN catalog_failures integer NOT NULL DEFAULT 0,
                      ADD COLUMN catalog_published boolean NOT NULL DEFAULT false,
                      ADD COLUMN catalog_recheck boolean NOT NULL DEFAULT false;
 CREATE INDEX IF NOT EXISTS sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;
 CREATE INDEX IF NOT EXISTS sessions_catalog_due ON sessions(catalog_recheck, catalog_due, id) WHERE catalog_due IS NOT NULL;

 -- Older delete acknowledgments did not retire the target or its native descendants.
 WITH RECURSIVE gone(id, root_id) AS (
  SELECT subject,root_id FROM operations WHERE kind='delete' AND state='done' AND (status BETWEEN 200 AND 299 OR status=404)
  UNION
  SELECT s.id,s.root_id FROM sessions s JOIN gone g ON s.parent_id=g.id AND s.root_id=g.root_id
 )
 UPDATE sessions s SET state='deleted',delete_pending=false
 FROM gone g WHERE s.id=g.id AND s.root_id=g.root_id AND s.state NOT IN ('deleted','retired');
 UPDATE root_heads h SET state='retired' FROM sessions s
 WHERE h.session_id=s.id AND s.state='deleted' AND h.state<>'retired';

 -- Existing ready worker sessions already contain the native snapshot; no worker I/O is needed.
 UPDATE sessions s SET catalog_token=gen_random_uuid(),catalog_due=statement_timestamp()
 FROM roots r WHERE s.root_id=r.id AND r.state NOT IN ('expiring','expired')
 AND s.state='ready' AND jsonb_typeof(s.projection)='object';
 UPDATE sessions s SET catalog_token=gen_random_uuid(),catalog_due=statement_timestamp(),catalog_recheck=true
 WHERE s.catalog_token IS NULL AND s.state IN ('deleted','retired') AND jsonb_typeof(s.projection)='object';

 -- All changes to the worker projection and lifetime stage publication in the same write.
 CREATE OR REPLACE FUNCTION stage_session_catalog() RETURNS trigger LANGUAGE plpgsql AS $stage$
 BEGIN
  IF NEW.state='ready' AND jsonb_typeof(NEW.projection)='object' THEN
   IF TG_OP='INSERT' OR OLD.state IS DISTINCT FROM NEW.state OR OLD.projection IS DISTINCT FROM NEW.projection THEN
    NEW.catalog_token := COALESCE(NEW.catalog_token,gen_random_uuid());
    NEW.catalog_due := clock_timestamp();
    NEW.catalog_failures := 0;
   END IF;
  ELSIF TG_OP='UPDATE' AND NEW.state IN ('deleted','retired') AND OLD.state NOT IN ('deleted','retired') AND NEW.catalog_token IS NOT NULL THEN
   NEW.catalog_due := clock_timestamp();
   NEW.catalog_recheck := true;
   NEW.catalog_failures := 0;
  END IF;
  RETURN NEW;
 END
 $stage$;
 CREATE TRIGGER stage_session_catalog BEFORE INSERT OR UPDATE OF state,projection ON sessions
 FOR EACH ROW EXECUTE FUNCTION stage_session_catalog();
END
$migration$;
