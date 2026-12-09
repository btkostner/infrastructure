CREATE TABLE IF NOT EXISTS notification_registry (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 state jsonb NOT NULL
);
INSERT INTO notification_registry (state) VALUES ('{"version":1,"bindings":{},"latest":{}}') ON CONFLICT DO NOTHING;

DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'operations'::regclass AND attname = 'notification_binding' AND NOT attisdropped) THEN
  RETURN;
 END IF;

 ALTER TABLE operations
  ADD COLUMN notification_binding text,
  ADD COLUMN notification_outcome text CHECK (notification_outcome IN ('succeeded','failed','interrupted')),
  ADD COLUMN notification_claimed_at timestamptz,
  ADD CHECK (notification_binding IS NULL OR (kind='prompt' AND subject<>'' AND native_id<>'')),
  ADD CHECK (notification_claimed_at IS NULL OR notification_outcome IS NOT NULL);
 CREATE INDEX operations_notification_ready ON operations(created_at,id)
  WHERE notification_binding IS NOT NULL AND notification_outcome IS NOT NULL;
END
$migration$;
