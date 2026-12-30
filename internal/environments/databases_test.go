package environments

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestDatabases(t *testing.T) {
	ctx := context.Background()
	d := &Databases{Admin: testenv.Postgres(t)}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	unowned := func(client.Object) error { return nil }
	ensure := func(ns string) {
		t.Helper()
		if err := d.ensure(ctx, c, ns, unowned); err != nil {
			t.Fatal(err)
		}
	}
	secret := func(ns string) *corev1.Secret {
		t.Helper()
		var s corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: PostgresSecret}, &s); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	// connect signs in as ns, to its own database or to another.
	connect := func(ns, database string) (*pgx.Conn, error) {
		t.Helper()
		// As the services read it, with the pool's setting in the URI.
		cfg, err := pgxpool.ParseConfig(string(secret(ns).Data[postgresURIKey]))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConns != poolConnections {
			t.Errorf("a pool of %d connections, want %d", cfg.MaxConns, poolConnections)
		}
		if database != "" {
			cfg.ConnConfig.Database = database
		}
		return pgx.ConnectConfig(ctx, cfg.ConnConfig)
	}
	exec := func(ns, sql string) {
		t.Helper()
		conn, err := connect(ns, "")
		if err != nil {
			t.Fatalf("%s in its own database: %v", ns, err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %s: %v", ns, sql, err)
		}
	}

	// Roles belong to the whole server, so no other run may use the names.
	id := strings.ToLower(rand.Text())[:12]
	shop, rival := "fb-shop-"+id, "fb-rival-"+id
	t.Cleanup(func() { _, _ = d.drop(context.Background(), shop), d.drop(context.Background(), rival) })
	ensure(shop)
	ensure(rival)
	exec(shop, `CREATE TABLE notes (text text)`)
	exec(rival, `CREATE TABLE notes (text text)`)

	for _, other := range []string{rival, "postgres", "template1"} {
		if conn, err := connect(shop, other); err == nil {
			_ = conn.Close(ctx)
			t.Errorf("shop's role can connect to %s", other)
		}
	}
	conn, err := connect(shop, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`CREATE ROLE mallory`, `CREATE DATABASE more`, `SET ROLE ` + pgx.Identifier{rival}.Sanitize(),
		`ALTER ROLE ` + pgx.Identifier{shop}.Sanitize() + ` CONNECTION LIMIT 1000`, `SET temp_file_limit = -1`,
		`COPY notes FROM '/etc/passwd'`, `COPY notes TO PROGRAM 'cat'`,
	} {
		if _, err := conn.Exec(ctx, sql); err == nil {
			t.Errorf("shop's role may run %s", sql)
		}
	}
	_ = conn.Close(ctx)

	// Again changes nothing.
	before := string(secret(shop).Data[postgresURIKey])
	ensure(shop)
	if string(secret(shop).Data[postgresURIKey]) != before {
		t.Error("a second run changed the password")
	}
	exec(shop, `SELECT * FROM notes`)

	// A lost Secret gets a new password, and the data stays.
	if err := c.Delete(ctx, secret(shop)); err != nil {
		t.Fatal(err)
	}
	ensure(shop)
	if string(secret(shop).Data[postgresURIKey]) == before {
		t.Error("the lost password still works")
	}
	exec(shop, `SELECT * FROM notes`)

	// A replaced server gets the database and role back, with the password
	// that the running pods have.
	if err := d.drop(ctx, shop); err != nil {
		t.Fatal(err)
	}
	if conn, err := connect(shop, ""); err == nil {
		_ = conn.Close(ctx)
		t.Fatal("the deleted database still answers")
	}
	ensure(shop)
	exec(shop, `CREATE TABLE notes (text text)`)
	exec(rival, `SELECT * FROM notes`)

	// The server's new CA reaches the services.
	d.CAFile = filepath.Join(t.TempDir(), "ca.crt")
	for _, ca := range []string{"first", "second"} {
		if err := os.WriteFile(d.CAFile, []byte(ca), 0o600); err != nil {
			t.Fatal(err)
		}
		ensure(shop)
		if got := string(secret(shop).Data[postgresCAKey]); got != ca {
			t.Errorf("CA = %q, want %q", got, ca)
		}
	}
	exec(shop, `SELECT * FROM notes`)
}

// The controller makes and deletes the database with the environment.
func TestEnvironmentDatabase(t *testing.T) {
	ctx := context.Background()
	d := &Databases{Admin: testenv.Postgres(t)}
	c, _ := setup(t, d)
	// Roles belong to the whole server, so no other run may use the name.
	name := "p" + strings.ToLower(rand.Text())[:12]
	ns := "fb-" + name + "-dev"
	t.Cleanup(func() { _ = d.drop(context.Background(), ns) })
	create(t, c, project(name))
	create(t, c, environment(name, "dev"))
	env := waitReason(t, c, name+"-dev", "Ready")
	if env.Status.PostgresSecret != PostgresSecret || env.Status.PostgresCASecret != "" {
		t.Errorf("status = %+v", env.Status)
	}
	exists := func() (ok bool) {
		if err := d.Admin.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1) OR EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, ns).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !exists() {
		t.Fatal("no database")
	}
	if err := c.Delete(ctx, environment(name, "dev")); err != nil {
		t.Fatal(err)
	}
	var n corev1.Namespace
	eventually(t, "the namespace to be deleted", func() bool {
		_ = c.Get(ctx, client.ObjectKey{Name: ns}, &n)
		return !n.DeletionTimestamp.IsZero()
	})
	if !exists() {
		t.Error("the database went before the pods")
	}
	n.Spec.Finalizers = nil // envtest has no namespace controller
	if err := c.SubResource("finalize").Update(ctx, &n); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the database to go", func() bool { return !exists() })
}
