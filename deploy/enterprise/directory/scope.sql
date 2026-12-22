-- Pin this transaction (and the trigger functions it creates) to the
-- application's current schema. Never fall through to another store.
DO $$
DECLARE
    target text := current_schema();
BEGIN
    IF target IS NULL OR target ~ '^pg_' OR NOT EXISTS (
        SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON c.relnamespace=n.oid
        WHERE n.nspname=target AND c.relname='agw_config_resources' AND c.relkind='r'
    ) THEN
        RAISE EXCEPTION 'No configuration store in the current schema (%)', target;
    END IF;
    PERFORM pg_catalog.set_config('search_path', pg_catalog.format('%I, pg_temp', target), true);
END $$;
