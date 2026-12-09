DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'operations'::regclass AND attname = 'request_key' AND NOT attisdropped) THEN
  RETURN;
 END IF;

 ALTER TABLE roots ADD COLUMN activity_version bigint NOT NULL DEFAULT 0,
                   ADD COLUMN native_busy boolean NOT NULL DEFAULT false,
                   ADD COLUMN admission_key text;
 CREATE UNIQUE INDEX roots_admission_key ON roots(source,project,admission_key) WHERE admission_key IS NOT NULL;
 ALTER TABLE sessions ADD COLUMN delete_pending boolean NOT NULL DEFAULT false;
 ALTER TABLE operations DROP CONSTRAINT operations_kind_check,
                        DROP CONSTRAINT operations_state_check,
                        ADD CONSTRAINT operations_kind_check CHECK (kind IN ('prepare', 'wake', 'create', 'prompt', 'fork', 'delete', 'mutation')),
                        ADD CONSTRAINT operations_state_check CHECK (state IN ('queued', 'running', 'accepted', 'done', 'uncertain')),
                        ADD COLUMN request_key text,
                        ADD COLUMN native_id text NOT NULL DEFAULT '',
                        ADD COLUMN method text NOT NULL DEFAULT '',
                        ADD COLUMN path text NOT NULL DEFAULT '',
                        ADD COLUMN content_type text NOT NULL DEFAULT '',
                        ADD COLUMN body bytea;

 UPDATE operations SET kind='wake' WHERE kind='prompt' AND subject='wake';
 UPDATE operations SET request_key=id,native_id=subject,method='POST',path='/api/session',
                       content_type='application/json',body=convert_to(payload::text,'UTF8')
 WHERE kind='create';
 -- Old placeholder rows do not contain the original method, body, or native ID. Never replay them.
 UPDATE operations SET state='uncertain',lease_until=NULL
 WHERE kind IN ('prompt','fork') AND state IN ('queued','running');
 -- Old timestamps were synthesized from HTTP responses; take a new native sample.
 UPDATE roots SET idle_since=NULL,observed_at=NULL WHERE state IN ('active','suspending','parked');

 CREATE UNIQUE INDEX operations_request_key ON operations(root_id, request_key) WHERE request_key IS NOT NULL;
 DROP INDEX operations_pending;
 CREATE INDEX operations_pending ON operations(root_id, created_at, id) WHERE state IN ('queued','running','accepted','uncertain');
END
$migration$;
