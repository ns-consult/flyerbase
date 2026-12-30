package environments

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PostgresSecret is in each env's namespace when environments share a
// Postgres server. The env chart takes it as postgres.existingSecret.
const PostgresSecret = "flyerbase-postgres"

// Keys of PostgresSecret.
const (
	postgresURIKey = "uri"
	postgresCAKey  = "ca.crt" // the chart's postgres.tls.caSecret
)

const (
	// connectionsPerRole is what one env can take of the server's
	// connections; poolConnections is what each of its pods opens at most.
	connectionsPerRole = 12
	poolConnections    = 4
	// tempFilesPerRole bounds what one query may spill to the shared disk.
	tempFilesPerRole = "1GB"
)

// Databases gives each environment a database and a role of its own on one
// shared Postgres server. It holds projections only: the commit log in the
// environment's NATS account is the source of truth (ADR-0009), so a database
// that is lost is built again from there.
type Databases struct {
	// Admin connects to the server as a superuser.
	Admin *pgxpool.Pool
	// CAFile holds the PEM certificate that signed the server's, for the
	// services to check it with. It is read each time, since CloudNativePG
	// replaces its CA about every three months. Empty leaves it unchecked.
	CAFile string

	closed   sync.Mutex
	isClosed bool
}

// ensure makes the env's database, and the Secret in its namespace that signs
// its services in to it.
func (d *Databases) ensure(ctx context.Context, c client.Client, ns string, own func(client.Object) error) error {
	if err := d.closeToPublic(ctx); err != nil {
		return err
	}
	var ca []byte
	if d.CAFile != "" {
		var err error
		if ca, err = os.ReadFile(d.CAFile); err != nil {
			return err
		}
	}
	var s corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: PostgresSecret}, &s)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		u, err := url.Parse(string(s.Data[postgresURIKey]))
		if err != nil || u.User == nil {
			return fmt.Errorf("secret %s/%s has no connection URI", ns, PostgresSecret)
		}
		password, _ := u.User.Password()
		// A server that was replaced knows neither the role nor the database.
		if err := d.create(ctx, ns, password, false); err != nil || bytes.Equal(s.Data[postgresCAKey], ca) {
			return err
		}
		s.Data[postgresCAKey] = ca
		return c.Update(ctx, &s)
	}
	// Until the Secret exists nobody has the password, so one that an earlier
	// try left behind is replaced.
	password := rand.Text()
	if err := d.create(ctx, ns, password, true); err != nil {
		return err
	}
	s = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: PostgresSecret},
		Data: map[string][]byte{postgresURIKey: []byte(d.uri(ns, password))}}
	if len(ca) > 0 {
		s.Data[postgresCAKey] = ca
	}
	setManagedBy(&s)
	if err := own(&s); err != nil {
		return err
	}
	return c.Create(ctx, &s)
}

// closeToPublic takes away what Postgres lets every role do by default:
// connect to the server's own databases.
func (d *Databases) closeToPublic(ctx context.Context) error {
	d.closed.Lock()
	defer d.closed.Unlock()
	if d.isClosed {
		return nil
	}
	if _, err := d.Admin.Exec(ctx, `REVOKE ALL ON DATABASE postgres, template1 FROM PUBLIC`); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	d.isClosed = true
	return nil
}

func (d *Databases) create(ctx context.Context, name, password string, reset bool) error {
	id := pgx.Identifier{name}.Sanitize()
	var role, database bool
	if err := d.Admin.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1), EXISTS (SELECT FROM pg_database WHERE datname = $1)`,
		name).Scan(&role, &database); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	var run []string
	// DDL takes no parameters. The password is letters and digits only: it is
	// rand.Text's, or read back from a Secret that only this controller writes.
	if strings.ContainsFunc(password, func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '0' || r > '9') }) || password == "" {
		return errors.New("postgres: a password that this controller did not make")
	}
	if !role {
		run = append(run, fmt.Sprintf(`CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION CONNECTION LIMIT %d PASSWORD '%s'`,
			id, connectionsPerRole, password),
			fmt.Sprintf(`ALTER ROLE %s SET temp_file_limit = '%s'`, id, tempFilesPerRole))
	} else if reset {
		run = append(run, fmt.Sprintf(`ALTER ROLE %s PASSWORD '%s'`, id, password))
	}
	if !database {
		run = append(run, fmt.Sprintf(`CREATE DATABASE %s OWNER %s TEMPLATE template0`, id, id))
	}
	if !database || reset {
		run = append(run, fmt.Sprintf(`REVOKE ALL ON DATABASE %s FROM PUBLIC`, id))
	}
	for _, q := range run {
		if _, err := d.Admin.Exec(ctx, q); err != nil {
			// Never the statement: it can hold the password.
			return fmt.Errorf("postgres: make the database %s: %w", name, err)
		}
	}
	return nil
}

// uri is the environment's connection to the server that Admin uses.
func (d *Databases) uri(name, password string) string {
	cfg := d.Admin.Config().ConnConfig
	u := url.URL{Scheme: "postgresql", User: url.UserPassword(name, password), Host: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), Path: "/" + name,
		RawQuery: fmt.Sprintf("pool_max_conns=%d", poolConnections)}
	return u.String()
}

// drop deletes the env's database and role.
func (d *Databases) drop(ctx context.Context, name string) error {
	id := pgx.Identifier{name}.Sanitize()
	for _, q := range []string{`DROP DATABASE IF EXISTS ` + id + ` WITH (FORCE)`, `DROP ROLE IF EXISTS ` + id} {
		if _, err := d.Admin.Exec(ctx, q); err != nil {
			return fmt.Errorf("postgres: delete the database %s: %w", name, err)
		}
	}
	return nil
}
