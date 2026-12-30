// Package natsconn connects Flyerbase's services and CLI to NATS as the
// project environment they serve.
//
// On a cluster shared between projects each environment has its own NATS
// account (ADR-0022), and a connection proves which one it belongs to with an
// nkey: the server holds the public key and the seed stays in the
// environment's namespace. Without a seed the connection is anonymous, which
// only a NATS server without accounts accepts.
//
// With a CA configured the connection is encrypted and the server has to
// present a certificate that the CA signed for the name dialed. There is no
// way back to plaintext: a server that doesn't offer TLS is refused.
package natsconn

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

const (
	// SeedEnv holds the nkey seed itself. The env chart sets it from a Secret.
	SeedEnv = "FLYERBASE_NATS_NKEY"
	// SeedFileEnv names a file that holds the seed, for the CLI.
	SeedFileEnv = "FLYERBASE_NATS_NKEY_FILE"
	// CAEnv holds the PEM certificates of the CAs that may sign the servers'
	// certificates. The env chart sets it from a ConfigMap (nats.tls).
	CAEnv = "FLYERBASE_NATS_CA"
	// CAFileEnv names a file that holds them. It is read again for every
	// connection, so a new CA needs no restart.
	CAFileEnv = "FLYERBASE_NATS_CA_FILE"
)

// pingEvery is how often a connection asks its server for a sign of life. Two that
// stay without an answer end it, and it goes on with another server. A server whose
// machine or zone is gone says nothing, and with the library's two minutes its
// clients would wait for it for up to six.
var pingEvery = 10 * time.Second

// Connect connects to url with opts, signing in with the nkey in SeedEnv or
// SeedFileEnv when one is set, and over TLS when CAEnv or CAFileEnv is.
func Connect(url string, opts ...nats.Option) (*nats.Conn, error) {
	auth, err := fromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if auth != nil {
		opts = append(opts, auth)
	}
	secure, err := TLS("")
	if err != nil {
		return nil, err
	}
	alive := []nats.Option{nats.PingInterval(pingEvery), nats.MaxPingsOutstanding(2)}
	return nats.Connect(url, append(append(alive, opts...), secure)...)
}

// TLS is the option that requires TLS and verifies the server with the CAs in
// CAEnv or CAFileEnv. Without either it changes nothing. serverName is the
// name the certificate must hold; empty means the host of the URL. A caller
// that dials an address it looked up passes the name it looked up.
func TLS(serverName string) (nats.Option, error) {
	return tlsFromEnv(os.Getenv, serverName)
}

func tlsFromEnv(getenv func(string) string, serverName string) (nats.Option, error) {
	inline, file := getenv(CAEnv), getenv(CAFileEnv)
	var roots nats.RootCAsHandler
	switch {
	case inline != "" && file != "":
		return nil, fmt.Errorf("set only one of %s and %s", CAEnv, CAFileEnv)
	case inline != "":
		pool, err := parseCAs([]byte(inline))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", CAEnv, err)
		}
		roots = func() (*x509.CertPool, error) { return pool, nil }
	case file != "":
		roots = func() (*x509.CertPool, error) {
			b, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", CAFileEnv, err)
			}
			pool, err := parseCAs(b)
			if err != nil {
				return nil, fmt.Errorf("%s: %s: %w", CAFileEnv, file, err)
			}
			return pool, nil
		}
		// A wrong path is a mistake to report at the start, also by a
		// service that otherwise keeps trying to connect.
		if _, err := roots(); err != nil {
			return nil, err
		}
	default:
		return func(*nats.Options) error { return nil }, nil
	}
	return func(o *nats.Options) error {
		o.Secure = true
		o.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
		o.RootCAsCB = roots
		return nil
	}, nil
}

func parseCAs(pem []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("holds no PEM certificate")
	}
	return pool, nil
}

func fromEnv(getenv func(string) string) (nats.Option, error) {
	seed, file := getenv(SeedEnv), getenv(SeedFileEnv)
	switch {
	case seed != "" && file != "":
		return nil, fmt.Errorf("set only one of %s and %s", SeedEnv, SeedFileEnv)
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", SeedFileEnv, err)
		}
		if seed = strings.TrimSpace(string(b)); seed == "" {
			return nil, fmt.Errorf("%s: %s is empty", SeedFileEnv, file)
		}
	case seed == "":
		return nil, nil
	}
	return Seed(strings.TrimSpace(seed))
}

// Seed is the option that signs in with a user nkey seed.
func Seed(seed string) (nats.Option, error) {
	// The parse errors of nkeys never carry the seed, but say no more than
	// that it is wrong, so it can't reach a log.
	kp, err := nkeys.FromSeed([]byte(seed))
	if err != nil {
		return nil, errors.New("the NATS nkey seed is not valid")
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return nil, errors.New("the NATS nkey seed is not valid")
	}
	if !nkeys.IsValidPublicUserKey(pub) {
		return nil, errors.New("the NATS nkey seed is not a user key (it should start with SU)")
	}
	return nats.Nkey(pub, kp.Sign), nil
}
