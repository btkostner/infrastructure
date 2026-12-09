DO $migration$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'roots'::regclass AND attname = 'delete_confirmed' AND NOT attisdropped) THEN
  RETURN;
 END IF;

 ALTER TABLE roots ADD COLUMN delete_confirmed boolean NOT NULL DEFAULT false;
 UPDATE roots r SET delete_confirmed=true
 WHERE r.state NOT IN ('expiring','expired') AND EXISTS (
  SELECT 1 FROM operations o WHERE o.root_id=r.id AND o.kind='delete' AND o.state='done' AND (o.status BETWEEN 200 AND 299 OR o.status=404)
 );
END
$migration$;
