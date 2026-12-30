// Package lakehouse registers the log archive's Parquet segments in an
// Apache Iceberg table, so DuckDB, Spark, Trino and other engines can query
// the history of a project environment as one table, without touching the
// serving path (agents.md A6).
//
// The catalog is Iceberg's SQL catalog in the projection's own Postgres
// (decided 2026-12-21): no catalog service to run, and its tables are backed
// up with the database. Segments are added in place, with no rewrite: the
// archiver writes every segment with the same schema (archive.Record), and
// the table maps its columns by name. One segment is one commit, so the
// table grows by a snapshot every few minutes, not per event.
package lakehouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	sqlcat "github.com/apache/iceberg-go/catalog/sql"
	_ "github.com/apache/iceberg-go/io/gocloud/s3" // s3:// file IO
	"github.com/apache/iceberg-go/table"
)

// Schema is the Iceberg schema of the log table, column for column the
// Parquet schema of archive.Record.
var Schema = iceberg.NewSchema(0,
	iceberg.NestedField{ID: 1, Name: "seq", Type: iceberg.PrimitiveTypes.Int64, Required: true, Doc: "commit log sequence"},
	iceberg.NestedField{ID: 2, Name: "subject", Type: iceberg.PrimitiveTypes.String, Required: true},
	iceberg.NestedField{ID: 3, Name: "time", Type: iceberg.PrimitiveTypes.TimestampTz, Required: true},
	iceberg.NestedField{ID: 4, Name: "type", Type: iceberg.PrimitiveTypes.String, Required: true},
	iceberg.NestedField{ID: 5, Name: "id", Type: iceberg.PrimitiveTypes.String, Required: true},
	iceberg.NestedField{ID: 6, Name: "path", Type: iceberg.PrimitiveTypes.String},
	iceberg.NestedField{ID: 7, Name: "auth_type", Type: iceberg.PrimitiveTypes.String},
	iceberg.NestedField{ID: 8, Name: "auth_id", Type: iceberg.PrimitiveTypes.String},
	iceberg.NestedField{ID: 9, Name: "correlation_id", Type: iceberg.PrimitiveTypes.String},
	iceberg.NestedField{ID: 10, Name: "transaction_id", Type: iceberg.PrimitiveTypes.String},
	iceberg.NestedField{ID: 11, Name: "event", Type: iceberg.PrimitiveTypes.String, Required: true, Doc: "the whole CloudEvent, JSON"},
)

// Config opens the catalog.
type Config struct {
	// DB holds the catalog tables (iceberg_tables and
	// iceberg_namespace_properties), created if missing.
	DB *sql.DB
	// Warehouse is where table metadata goes, such as
	// s3://fb-demo-dev-log/iceberg.
	Warehouse string
	// S3 endpoint and credentials for metadata and for reading segment
	// footers. Empty values fall back to the AWS defaults.
	S3Endpoint, S3Region, S3AccessKey, S3SecretKey string
}

// Open connects the SQL catalog named "flyerbase".
func Open(ctx context.Context, c Config) (catalog.Catalog, error) {
	props := iceberg.Properties{"warehouse": c.Warehouse, "init_catalog_tables": "true"}
	for k, v := range map[string]string{"s3.endpoint": c.S3Endpoint, "s3.region": c.S3Region,
		"s3.access-key-id": c.S3AccessKey, "s3.secret-access-key": c.S3SecretKey} {
		if v != "" {
			props[k] = v
		}
	}
	if c.S3Endpoint != "" {
		// SeaweedFS, MinIO and the like serve path-style URLs.
		props["s3.force-virtual-addressing"] = "false"
		// Without it Cloud Storage refuses the client's signature and checksums.
		props["s3.compat-mode"] = "true"
	}
	cat, err := sqlcat.NewCatalog(ctx, "flyerbase", c.DB, sqlcat.Postgres, props)
	if err != nil {
		return nil, fmt.Errorf("iceberg catalog: %w", err)
	}
	return cat, nil
}

// Table is the log table of one commit log stream.
type Table struct {
	Catalog catalog.Catalog
	// Namespace, such as demo_dev, and Name, such as log_fb_demo_dev_db_default.
	Namespace, Name string
	// Location maps an archive key to the URL the table records, such as
	// s3://fb-demo-dev-log/{key}.
	Location func(key string) string

	// mu serializes Register: on a sharded database every shard's
	// archiver registers into the same table (ADR-0013).
	mu sync.Mutex
}

// Ident is the table's catalog identifier.
func (t *Table) Ident() table.Identifier { return table.Identifier{t.Namespace, t.Name} }

// Ensure creates the namespace and the table if they are missing.
func (t *Table) Ensure(ctx context.Context) (*table.Table, error) {
	tbl, err := t.Catalog.LoadTable(ctx, t.Ident())
	if err == nil {
		return tbl, nil
	}
	if !errors.Is(err, catalog.ErrNoSuchTable) {
		return nil, err
	}
	if err := t.Catalog.CreateNamespace(ctx, table.Identifier{t.Namespace}, nil); err != nil && !errors.Is(err, catalog.ErrNamespaceAlreadyExists) {
		return nil, err
	}
	tbl, err = t.Catalog.CreateTable(ctx, t.Ident(), Schema, catalog.WithProperties(iceberg.Properties{
		"flyerbase.source":                        "commit log archive",
		table.MetadataDeleteAfterCommitEnabledKey: Retention[table.MetadataDeleteAfterCommitEnabledKey],
		table.MetadataPreviousVersionsMaxKey:      Retention[table.MetadataPreviousVersionsMaxKey],
	}))
	if errors.Is(err, catalog.ErrTableAlreadyExists) {
		return t.Catalog.LoadTable(ctx, t.Ident())
	}
	return tbl, err
}

// Files lists the data files the table holds now.
func Files(ctx context.Context, tbl *table.Table) (map[string]bool, error) {
	out := map[string]bool{}
	if tbl.CurrentSnapshot() == nil {
		return out, nil
	}
	tasks, err := tbl.Scan().PlanFiles(ctx)
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		out[task.File.FilePath()] = true
	}
	return out, nil
}

// Register adds the segments at keys that the table does not hold yet, in
// one commit. Registering a key twice is a no-op, so a restarted archiver
// can register everything it finds. Shards' archivers may share a Table and
// call it at once. A commit that still loses a race with other writers after
// iceberg-go's own retries is rebuilt from the table as it is now.
func (t *Table) Register(ctx context.Context, keys []string) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var err error
	for range commitTries {
		var n int
		if n, err = t.register(ctx, keys); !errors.Is(err, table.ErrCommitFailed) {
			return n, err
		}
	}
	return 0, err
}

// commitTries is how often Register rebuilds a commit that lost a race.
const commitTries = 5

func (t *Table) register(ctx context.Context, keys []string) (int, error) {
	tbl, err := t.Ensure(ctx)
	if err != nil {
		return 0, err
	}
	have, err := Files(ctx, tbl)
	if err != nil {
		return 0, err
	}
	var add []string
	for _, k := range keys {
		if loc := t.Location(k); !have[loc] && strings.HasSuffix(k, ".parquet") {
			add = append(add, loc)
			have[loc] = true
		}
	}
	if len(add) == 0 {
		return 0, nil
	}
	tx := tbl.NewTransaction()
	if err := tx.AddDataFilesByPath(ctx, add, iceberg.Properties{"flyerbase.segments": fmt.Sprint(len(add))}, false); err != nil {
		return 0, fmt.Errorf("add segments: %w", err)
	}
	if _, err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return len(add), nil
}

// Replace swaps the data file of segment key old for key next, the
// segment rewritten without erased events (ADR-0014, section 4), then
// expires every earlier snapshot so no snapshot still reads old: with
// cleanup, iceberg-go deletes the old data file and the manifests that
// named it. Its signature fits archive.Rewrite's swap. Running it again
// after it succeeded does nothing.
func (t *Table) Replace(ctx context.Context, old, next string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var err error
	for range commitTries {
		if err = t.replace(ctx, t.Location(old), t.Location(next)); !errors.Is(err, table.ErrCommitFailed) {
			return err
		}
	}
	return err
}

// Retention keeps old table metadata files from piling up once their
// snapshots are expired.
var Retention = iceberg.Properties{
	table.MetadataDeleteAfterCommitEnabledKey: "true",
	table.MetadataPreviousVersionsMaxKey:      "1",
}

func (t *Table) replace(ctx context.Context, old, next string) error {
	tbl, err := t.Ensure(ctx)
	if err != nil {
		return err
	}
	have, err := Files(ctx, tbl)
	if err != nil {
		return err
	}
	if have[old] || !have[next] {
		tx := tbl.NewTransaction()
		if err := tx.SetProperties(Retention); err != nil {
			return err
		}
		if have[old] {
			err = tx.ReplaceDataFilesByPath(ctx, []string{old}, []string{next}, iceberg.Properties{"flyerbase.erasure": "rewrite"})
		} else {
			err = tx.AddDataFilesByPath(ctx, []string{next}, iceberg.Properties{"flyerbase.segments": "1"}, false)
		}
		if err != nil {
			return fmt.Errorf("replace %s: %w", old, err)
		}
		if tbl, err = tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
	}
	if len(tbl.Metadata().Snapshots()) <= 1 {
		return nil
	}
	tx := tbl.NewTransaction()
	if err := tx.ExpireSnapshotsWithContext(ctx, table.WithOlderThan(0), table.WithRetainLast(1)); err != nil {
		return fmt.Errorf("expire snapshots: %w", err)
	}
	if _, err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
