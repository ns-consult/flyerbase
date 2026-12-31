-- Loads the changes of chosen collections from the commit log's archive into DuckDB
-- (docs/warehouse.md). Run it as often as rows are needed: each run adds what is new.
--
--   SET VARIABLE flyerbase_archive = 's3://fb-acme-prod-log/log/FB_ACME_PROD_DB_DEFAULT';
--   SET VARIABLE flyerbase_collections = ['posts', 'comments'];
--
-- The archive is the directory of the database's stream. A sharded database has one for
-- each shard: .../FB_ACME_PROD_DB_DEFAULT_S*. A collection is given by its last name, and
-- comments then stands for the comments of every post.

CREATE TABLE IF NOT EXISTS flyerbase_log (
  stream           VARCHAR,     -- the commit log's stream, one for each shard
  seq              BIGINT,      -- the order of the changes in it
  time             TIMESTAMPTZ,
  type             VARCHAR,     -- dev.flyerbase.document.v1.created and so on
  id               VARCHAR,     -- of the event: the one a Function gets
  path             VARCHAR,
  collection_group VARCHAR,
  changed_by_type  VARCHAR,     -- user, workload, system and so on
  changed_by       VARCHAR,
  transaction_id   VARCHAR,     -- shared by the changes of one batch or transaction
  correlation_id   VARCHAR,
  before           JSON,
  after            JSON,
  after_types      JSON
);

-- How far each stream has been read for each collection, so that one that is added to the
-- list later gets its whole history.
CREATE TABLE IF NOT EXISTS flyerbase_loaded (
  stream VARCHAR, collection_group VARCHAR, seq BIGINT, PRIMARY KEY (stream, collection_group)
);

BEGIN;

-- A segment that an erasure has written again has a later revision (.r1) beside it for a
-- moment. Only the last revision of each counts.
CREATE OR REPLACE TEMP TABLE flyerbase_files AS
  SELECT file, regexp_extract(file, '/([^/]+)/date=[^/]+/[^/]+$', 1) AS stream,
    regexp_extract(file, '/([0-9]+)-([0-9]+)[^/]*$', 2)::BIGINT AS last
  FROM glob(getvariable('flyerbase_archive') || '/date=*/*.parquet')
  QUALIFY row_number() OVER (
    PARTITION BY regexp_replace(file, '([.]r[0-9]+)?[.]parquet$', '')
    ORDER BY coalesce(try_cast(regexp_extract(file, '[.]r([0-9]+)[.]parquet$', 1) AS BIGINT), 0) DESC) = 1;

CREATE OR REPLACE TEMP TABLE flyerbase_wanted AS
  SELECT s.stream, c.name AS collection_group, coalesce(l.seq, 0) AS after
  FROM (SELECT DISTINCT stream FROM flyerbase_files) s
  CROSS JOIN (SELECT DISTINCT unnest(getvariable('flyerbase_collections')::VARCHAR[]) AS name) c
  LEFT JOIN flyerbase_loaded l ON l.stream = s.stream AND l.collection_group = c.name;

-- Two segments can hold the same change after a crash of the archiver: it is taken once.
INSERT INTO flyerbase_log
  SELECT f.stream, r.seq, r.time, r.type, r.id, r.path, w.collection_group,
    r.auth_type, r.auth_id, nullif(r.transaction_id, ''), nullif(r.correlation_id, ''),
    r.event::JSON -> '$.data.old', CASE
      WHEN r.type NOT LIKE '%.deleted' AND r.type NOT LIKE '%.erased' THEN coalesce(r.event::JSON -> '$.data.new', '{}')
    END, r.event::JSON -> '$.data.types'
  FROM read_parquet(getvariable('flyerbase_archive') || '/date=*/*.parquet', filename = true, hive_partitioning = false) r
  JOIN flyerbase_files f ON f.file = r.filename
  JOIN flyerbase_wanted w ON w.stream = f.stream AND r.seq > w.after
    AND w.collection_group = split_part(r.path, '/', -2)
  WHERE r.path <> '' AND f.last > (SELECT min(after) FROM flyerbase_wanted)
  QUALIFY row_number() OVER (PARTITION BY f.stream, r.seq) = 1;

INSERT OR REPLACE INTO flyerbase_loaded
  SELECT w.stream, w.collection_group, max(f.last) FROM flyerbase_wanted w JOIN flyerbase_files f USING (stream) GROUP BY ALL;

-- An erased document's earlier changes go from here too. What says so, and that it was
-- there, stays.
DELETE FROM flyerbase_log l USING (
    SELECT stream, path, max(seq) AS seq FROM flyerbase_log WHERE type LIKE '%.erased' GROUP BY ALL
  ) e WHERE l.stream = e.stream AND l.path = e.path AND l.seq < e.seq;

COMMIT;

-- One row for each change. before_types and after_types name the values that plain JSON
-- can't tell, by field: {"due": "timestamp", "home": "geopoint"}. The log keeps the types
-- of the new values only, and those of the old ones are what the change before had.
CREATE OR REPLACE VIEW flyerbase_changes AS
  SELECT stream, seq, time, path, collection_group,
    regexp_replace(path, '/[^/]+$', '') AS collection,
    split_part(path, '/', -1) AS document_id,
    CASE WHEN type LIKE '%.created' THEN 'create' WHEN type LIKE '%.deleted' THEN 'delete'
      WHEN type LIKE '%.erased' THEN 'erase' ELSE 'update' END AS operation,
    before,
    CASE WHEN before IS NOT NULL THEN lag(after_types) OVER (PARTITION BY stream, path ORDER BY seq) END AS before_types,
    after, after_types, changed_by_type, changed_by, transaction_id, correlation_id, id AS event_id
  FROM flyerbase_log;

-- The documents as they are now.
CREATE OR REPLACE VIEW flyerbase_documents AS
  SELECT path, collection_group, collection, document_id, after AS data, after_types AS types, time AS update_time
  FROM flyerbase_changes
  QUALIFY row_number() OVER (PARTITION BY stream, path ORDER BY seq DESC) = 1 AND after IS NOT NULL;
