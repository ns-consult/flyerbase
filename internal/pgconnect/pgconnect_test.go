package pgconnect

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ns-consult/flyerbase/internal/testcert"
)

// serve plays a Postgres server that lets everybody in, with the certificate
// that dir holds at the time of each connection. An empty dir has no TLS.
func serve(t *testing.T, dir string) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				b := pgproto3.NewBackend(c, c)
				m, err := b.ReceiveStartupMessage()
				if _, ok := m.(*pgproto3.SSLRequest); ok && err == nil {
					if dir == "" {
						_, _ = c.Write([]byte("N"))
					} else {
						_, _ = c.Write([]byte("S"))
						cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
						if err != nil {
							return
						}
						c = tls.Server(c, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}})
						b = pgproto3.NewBackend(c, c)
					}
					_, err = b.ReceiveStartupMessage()
				}
				if err != nil {
					return
				}
				b.Send(&pgproto3.AuthenticationOk{})
				b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				_ = b.Flush()
				_, _ = b.Receive()
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func connect(t *testing.T, url string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := New(ctx, url)
	if err != nil {
		return err
	}
	defer p.Close()
	// As the projection opens its connections beside the pool.
	c, err := pgx.ConnectConfig(ctx, p.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	if _, ok := c.PgConn().Conn().(*tls.Conn); !ok && os.Getenv(CAFileEnv) != "" {
		t.Errorf("%s: connected without TLS", url)
	}
	return c.Close(ctx)
}

func TestVerifiesTheServer(t *testing.T) {
	ca, other := testcert.New(t), testcert.New(t)
	dir, wrong, foreign := t.TempDir(), t.TempDir(), t.TempDir()
	ca.Issue(t, dir, 2, "localhost")
	ca.Issue(t, wrong, 3, "somebody-else")
	other.Issue(t, foreign, 4, "localhost")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, []byte(ca.PEM), 0o600); err != nil {
		t.Fatal(err)
	}
	good, name, signer, plain := serve(t, dir), serve(t, wrong), serve(t, foreign), serve(t, "")
	url := func(port int, q string) string { return fmt.Sprintf("postgres://u@localhost:%d/db%s", port, q) }

	for what, u := range map[string]string{"another name": url(name, ""), "another CA": url(signer, ""), "no TLS": url(plain, "")} {
		if err := connect(t, u); err != nil {
			t.Fatalf("%s, no CA configured: %v", what, err)
		}
	}
	t.Setenv(CAFileEnv, caFile)
	for what, u := range map[string]string{
		"another name":          url(name, ""),
		"another CA":            url(signer, ""),
		"another CA, disabled":  url(signer, "?sslmode=disable"),
		"no TLS":                url(plain, ""),
		"no TLS, disabled":      url(plain, "?sslmode=disable"),
		"no TLS on either host": fmt.Sprintf("postgres://u@localhost:%d,localhost:%d/db", plain, signer),
	} {
		if connect(t, u) == nil {
			t.Errorf("%s: connected", what)
		}
	}
	for what, u := range map[string]string{
		"the right one":           url(good, ""),
		"disabled in the URL":     url(good, "?sslmode=disable"),
		"the second of two hosts": fmt.Sprintf("postgres://u@localhost:%d,localhost:%d/db", plain, good),
	} {
		if err := connect(t, u); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// CloudNativePG replaces the CA under running services.
func TestReadsTheCAAgain(t *testing.T) {
	ca, next := testcert.New(t), testcert.New(t)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	use := func(c testcert.CA, serial int64) {
		t.Helper()
		c.Issue(t, dir, serial, "localhost")
		if err := os.WriteFile(caFile, []byte(c.PEM), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	use(ca, 2)
	t.Setenv(CAFileEnv, caFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := New(ctx, fmt.Sprintf("postgres://u@localhost:%d/db", serve(t, dir)))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for i, c := range []testcert.CA{ca, next} {
		use(c, int64(3+i))
		p.Reset()
		conn, err := p.Acquire(ctx)
		if err != nil {
			t.Fatalf("CA %d: %v", i, err)
		}
		conn.Release()
	}
}

func TestRefusesABadCAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, []byte("nothing"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{file, file + ".missing"} {
		t.Setenv(CAFileEnv, f)
		if p, err := New(context.Background(), "postgres://u@localhost/db"); err == nil {
			p.Close()
			t.Errorf("%s: no error", f)
		}
	}
}
