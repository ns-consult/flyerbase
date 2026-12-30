package privateca_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/privateca"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testcert"
)

// client was made before anybody called Trust, as some packages do.
var client = &http.Client{Transport: http.DefaultTransport, Timeout: 10 * time.Second}

// Trust changes the whole process, so each case has one of its own: this test's
// program again, which asks the server once in each way.
const askEnv = "FLYERBASE_TEST_ASK"

func init() {
	url := os.Getenv(askEnv)
	if url == "" {
		return
	}
	if err := privateca.Trust(); err != nil {
		_, _ = os.Stdout.WriteString("not started: " + err.Error())
		os.Exit(0)
	}
	say := func(what string, err error) {
		var unknown x509.UnknownAuthorityError
		answer := "refused"
		switch {
		case err == nil:
			answer = "ok"
		case !errors.As(err, &unknown):
			answer = err.Error()
		}
		_, _ = os.Stdout.WriteString(what + " " + answer + "\n")
	}
	res, err := client.Get(url)
	if err == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	say("https", err)
	say("s3", storage.NewS3(storage.S3Config{Endpoint: url, Bucket: "b", AccessKey: "a", SecretKey: "s"}).EnsureBucket(context.Background()))
	os.Exit(0)
}

func serve(t *testing.T, ca testcert.CA) string {
	t.Helper()
	dir := t.TempDir()
	ca.Issue(t, dir, 2, "localhost")
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	s.StartTLS()
	t.Cleanup(s.Close)
	return strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
}

func write(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestTrust(t *testing.T) {
	public, company, other := testcert.New(t), testcert.New(t), testcert.New(t)
	publicURL, companyURL := serve(t, public), serve(t, company)
	const yes, no = "https ok\ns3 ok\n", "https refused\ns3 refused\n"
	for name, c := range map[string]struct {
		url  string
		env  []string
		want string
	}{
		"a public certificate":               {publicURL, nil, yes},
		"a company's without its CA":         {companyURL, nil, no},
		"a company's with its CA":            {companyURL, []string{privateca.Env + "=" + company.PEM}, yes},
		"with its CA in a file":              {companyURL, []string{privateca.FileEnv + "=" + write(t, company.PEM)}, yes},
		"with two CAs":                       {companyURL, []string{privateca.Env + "=" + other.PEM + company.PEM}, yes},
		"with another CA":                    {companyURL, []string{privateca.Env + "=" + other.PEM}, no},
		"a public one beside the company's":  {publicURL, []string{privateca.Env + "=" + company.PEM}, yes},
		"something that isn't a certificate": {publicURL, []string{privateca.Env + "=hello"}, "not started: FLYERBASE_CA holds no PEM certificate"},
		"a file that isn't there":            {publicURL, []string{privateca.FileEnv + "=/nowhere"}, "not started: FLYERBASE_CA_FILE: open /nowhere: no such file or directory"},
		"both":                               {publicURL, []string{privateca.Env + "=a", privateca.FileEnv + "=b"}, "not started: set only one of FLYERBASE_CA and FLYERBASE_CA_FILE"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // this test's own program
			// SSL_CERT_FILE stands in for the public authorities.
			cmd.Env = append([]string{askEnv + "=" + c.url, "SSL_CERT_DIR=" + t.TempDir(), "SSL_CERT_FILE=" + write(t, public.PEM)}, c.env...)
			got, err := cmd.CombinedOutput()
			if err != nil || string(got) != c.want {
				t.Errorf("%v: got %q, want %q", err, got, c.want)
			}
		})
	}
}
