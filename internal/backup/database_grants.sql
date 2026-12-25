-- Run as the application owner. Grant only missing privileges in this
-- database, including objects created since the previous snapshot. Neither
-- the owner nor the dump login needs a cluster-wide read grant.
SET search_path = pg_catalog;
BEGIN;
SET LOCAL lock_timeout = '10s';
DO $grants$
DECLARE
    reader name := current_database();
    reader_id oid;
    obj record;
BEGIN
    SELECT oid INTO reader_id FROM pg_roles
    WHERE rolname = reader AND rolcanlogin AND rolbypassrls AND NOT rolsuper;
    IF reader_id IS NULL OR reader !~ '^db_' THEN
        RAISE EXCEPTION 'Database backup login is not ready';
    END IF;
    IF NOT has_database_privilege(reader, reader, 'CONNECT') THEN
        EXECUTE format('GRANT CONNECT ON DATABASE %I TO %I', reader, reader);
    END IF;
    FOR obj IN
        SELECT nspname FROM pg_namespace
        WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'
          AND NOT has_schema_privilege(reader, oid, 'USAGE')
    LOOP
        EXECUTE format('GRANT USAGE ON SCHEMA %I TO %I', obj.nspname, reader);
    END LOOP;
    FOR obj IN
        SELECT n.nspname, c.relname, c.relkind
        FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
          AND c.relkind IN ('r', 'p', 'm', 'S')
          AND NOT has_table_privilege(reader, c.oid, 'SELECT')
    LOOP
        EXECUTE format('GRANT SELECT ON %s %I.%I TO %I',
            CASE WHEN obj.relkind = 'S' THEN 'SEQUENCE' ELSE 'TABLE' END,
            obj.nspname, obj.relname, reader);
    END LOOP;
    FOR obj IN
        SELECT oid FROM pg_largeobject_metadata
        WHERE NOT EXISTS (SELECT FROM aclexplode(lomacl)
                          WHERE grantee = reader_id AND privilege_type = 'SELECT')
    LOOP
        EXECUTE format('GRANT SELECT ON LARGE OBJECT %s TO %I', obj.oid, reader);
    END LOOP;
END
$grants$;
COMMIT;
