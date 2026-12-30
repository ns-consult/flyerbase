// Package pgconnect opens the Postgres pools of Flyerbase's services and CLI.
//
// pgx asks for TLS by default, but takes any certificate and goes on without
// TLS where the server has none. With a CA file configured, a connection is
// made only over TLS to a server whose certificate that CA signed for the
// host in the URL.
package pgconnect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CAFileEnv names a file with the PEM certificates of the CAs that may sign
// the server's certificate. The env chart mounts it (postgres.tls). It is read
// again for every connection: CloudNativePG replaces its CA about every three
// months, while the services run. pgx itself reads sslrootcert only once.
const CAFileEnv = "FLYERBASE_PG_CA_FILE"

// New opens a pool to url, verifying the server when CAFileEnv is set.
func New(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if file := os.Getenv(CAFileEnv); file != "" {
		if err := verify(&cfg.ConnConfig.Config, file); err != nil {
			return nil, err
		}
	}
	cfg.ConnConfig.DialFunc = dial
	return pgxpool.NewWithConfig(ctx, cfg)
}

// silence is how long a server may leave what it was sent without an
// acknowledgement. A server whose machine or zone is gone sends none, and Linux
// tries again for a quarter of an hour before it ends the connection. A query that
// takes long isn't silence: the server's kernel acknowledges it at once.
const silence = 30 * time.Second

// dial connects so that a server that is gone without a word is noticed.
func dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Control: endWhenSilent, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 4}}
	return d.DialContext(ctx, network, addr)
}

// verify makes cfg, and every copy of it, connect over verified TLS only,
// whatever sslmode its URL has.
func verify(cfg *pgconn.Config, caFile string) error {
	// A wrong path is a mistake to report at the start, not at each query.
	if _, err := readCAs(caFile); err != nil {
		return err
	}
	// With sslmode=prefer each host is listed twice, the second time without
	// TLS. Keep one entry per host.
	cfg.TLSConfig = verified(cfg.Host, caFile)
	type addr struct {
		host string
		port uint16
	}
	seen := map[addr]bool{{cfg.Host, cfg.Port}: true}
	var others []*pgconn.FallbackConfig
	for _, f := range cfg.Fallbacks {
		if a := (addr{f.Host, f.Port}); !seen[a] {
			seen[a] = true
			others = append(others, &pgconn.FallbackConfig{Host: f.Host, Port: f.Port, TLSConfig: verified(f.Host, caFile)})
		}
	}
	cfg.Fallbacks = others
	return nil
}

func verified(host, caFile string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		// Go's own check has a fixed set of CAs. VerifyConnection does the
		// same check, on every handshake, with the CAs the file has now.
		InsecureSkipVerify: true, //nolint:gosec // see VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			roots, err := readCAs(caFile)
			if err != nil {
				return err
			}
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the Postgres server sent no certificate")
			}
			between := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				between.AddCert(c)
			}
			_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, DNSName: host})
			return err
		},
	}
}

func readCAs(file string) (*x509.CertPool, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", CAFileEnv, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("%s: %s holds no PEM certificate", CAFileEnv, file)
	}
	return pool, nil
}
