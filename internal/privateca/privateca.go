// Package privateca lets Flyerbase's programs trust a certificate authority
// that isn't public, beside the public ones: one of a company's own that signs
// the certificate of its object store or its identity provider
// (docs/encryption.md).
package privateca

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
)

const (
	// Env holds the PEM certificates of the authorities to trust as well. The
	// env chart sets it from a ConfigMap (tls.caConfigMap).
	Env = "FLYERBASE_CA"
	// FileEnv names a file that holds them, for the CLI.
	FileEnv = "FLYERBASE_CA_FILE"
)

var roots *x509.CertPool

// Trust reads Env or FileEnv and has every later connection of
// http.DefaultTransport trust those certificates too. A program calls it before
// its first request. Without either variable it changes nothing.
func Trust() error {
	pool, err := fromEnv(os.Getenv)
	if err != nil || pool == nil {
		return err
	}
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return errors.New("http.DefaultTransport was replaced")
	}
	Use(t, pool) // in place: clients made earlier hold it
	roots = pool
	return nil
}

// Roots is what Trust read, with the public authorities, for clients with a
// transport of their own. Nil means the public ones alone, as in tls.Config.
func Roots() *x509.CertPool { return roots }

// Use has t trust pool. Nil changes nothing.
func Use(t *http.Transport, pool *x509.CertPool) {
	if pool == nil {
		return
	}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	t.TLSClientConfig.RootCAs = pool
}

func fromEnv(getenv func(string) string) (*x509.CertPool, error) {
	pem, name, file := []byte(getenv(Env)), Env, getenv(FileEnv)
	switch {
	case len(pem) > 0 && file != "":
		return nil, fmt.Errorf("set only one of %s and %s", Env, FileEnv)
	case file != "":
		var err error
		if pem, err = os.ReadFile(file); err != nil {
			return nil, fmt.Errorf("%s: %w", FileEnv, err)
		}
		name = FileEnv
	case len(pem) == 0:
		return nil, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("the public authorities: %w", err)
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", name)
	}
	return pool, nil
}
