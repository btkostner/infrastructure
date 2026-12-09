DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'operations'::regclass AND attname = 'result_content_type' AND NOT attisdropped) THEN
  RETURN;
 END IF;

 ALTER TABLE operations ALTER COLUMN result TYPE bytea USING convert_to(result::text, 'UTF8'),
                        ADD COLUMN result_content_type text NOT NULL DEFAULT '';
 UPDATE operations SET result_content_type='application/json' WHERE result IS NOT NULL;
 CREATE UNIQUE INDEX operations_prompt_native_id ON operations(root_id, native_id) WHERE kind='prompt' AND native_id<>'';
END
$migration$;
