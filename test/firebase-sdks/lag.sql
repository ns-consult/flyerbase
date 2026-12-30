-- Makes the projection fall behind the commit log: every batch of events
-- takes this much longer to apply. cluster.sh runs it in the env's database.
-- lagged counts the batches, to show that it was so.
CREATE SEQUENCE IF NOT EXISTS lagged;
CREATE OR REPLACE FUNCTION lag_behind() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
  PERFORM nextval('public.lagged'), pg_sleep(0.3);
  RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER lag_behind AFTER UPDATE ON projection_generations
  FOR EACH STATEMENT EXECUTE FUNCTION lag_behind();
