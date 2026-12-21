package main

import (
	"context"
	"database/sql"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx", for the Iceberg catalog

	"github.com/ns-consult/flyerbase/internal/archive/lakehouse"
	"github.com/ns-consult/flyerbase/internal/subject"
)

type s3Config struct{ endpoint, region, key, secret string }

// logTable is the Iceberg table of the archived commit log: namespace
// {project}_{env}, table log_{database}, in the SQL catalog in the
// projection's Postgres, with metadata under s3://{bucket}/iceberg.
func logTable(ctx context.Context, pgURL, bucket string, scope subject.Scope, c s3Config) (*lakehouse.Table, error) {
	db, err := sql.Open("pgx", pgURL)
	if err != nil {
		return nil, err
	}
	cat, err := lakehouse.Open(ctx, lakehouse.Config{DB: db, Warehouse: "s3://" + bucket + "/iceberg",
		S3Endpoint: c.endpoint, S3Region: c.region, S3AccessKey: c.key, S3SecretKey: c.secret})
	if err != nil {
		return nil, err
	}
	return &lakehouse.Table{Catalog: cat, Namespace: ident(scope.Project + "_" + scope.Env), Name: ident("log_" + scope.Database),
		Location: func(key string) string { return "s3://" + bucket + "/" + key }}, nil
}

// ident makes a catalog identifier: lower case, with anything but letters,
// digits and underscores as underscores.
func ident(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '_'
	}, s)
}
