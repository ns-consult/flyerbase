// Package testenv starts the backing services that integration tests need:
// an embedded NATS JetStream server, and Postgres when one is configured.
package testenv

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// NATS starts an in-process JetStream server for the test and returns a
// connected JetStream client.
func NATS(t testing.TB) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	opts := &server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, MaxPayload: 8 << 20, // commitlog.MaxPayload
		StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	}
	s, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return nc, js
}

// FreeAddr is an address on this machine where nothing listens, for a program
// that the test starts and that has to be told where to listen. Its port is
// one that no system gives to somebody who asks for any free one (":0", or
// the near end of a connection): with such a port, another test that runs at
// the same time could get it before the program does, and then see the calls
// that are meant for the program. The packages of a test run are programs of
// their own beside each other, so the port is also marked as taken, until this
// test ends, for whoever else asks here.
func FreeAddr(t testing.TB) string {
	t.Helper()
	const first, count = 10000, 6000
	var last error
	for range 100 {
		n, err := rand.Int(rand.Reader, big.NewInt(count))
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.FormatInt(first+n.Int64(), 10)
		free, ok := mark(port)
		if !ok {
			last = fmt.Errorf("port %s is another test's", port)
			continue
		}
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			free()
			last = err
			continue
		}
		t.Cleanup(free)
		_ = l.Close()
		return l.Addr().String()
	}
	t.Fatalf("no free port on this machine: %v", last)
	return ""
}

// mark says to all tests on this machine that a port is taken, with a file of
// its name, until free is called. A mark that is older than any test run was
// left by a test that was killed. Where no file can be written there are no
// marks, and the port is only tried.
func mark(port string) (free func(), ok bool) {
	dir := filepath.Join(os.TempDir(), "flyerbase-test-ports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}, true
	}
	name := filepath.Join(dir, port)
	if old, err := os.Stat(name); err == nil && time.Since(old.ModTime()) > time.Hour {
		_ = os.Remove(name)
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // the name is a number
	if errors.Is(err, fs.ErrExist) {
		return nil, false
	}
	if err != nil {
		return func() {}, true
	}
	_ = f.Close()
	return func() { _ = os.Remove(name) }, true
}

// service is where a test finds the service that an environment variable
// names. Without the variable the test is skipped, so plain `go test ./...`
// works anywhere. CI sets it, and FLYERBASE_TEST_NO_SKIP: there a test without
// its service fails, since nobody would see that it was skipped.
func service(t testing.TB, name string) string {
	t.Helper()
	url := os.Getenv(name)
	if url == "" && os.Getenv("FLYERBASE_TEST_NO_SKIP") != "" {
		t.Fatalf("%s not set, and FLYERBASE_TEST_NO_SKIP is: this job doesn't have the service that the test needs", name)
	}
	if url == "" {
		t.Skip(name + " not set")
	}
	return url
}

// Postgres connects to FLYERBASE_TEST_PG and gives the test its own schema,
// dropped afterwards, or skips the test.
func Postgres(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := service(t, "FLYERBASE_TEST_PG")
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := schemaName(t.Name())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	return pool
}

// schemaName is a name for a test's schema that no other has. The names of two tests
// can begin alike, and both can ask in the same moment. Postgres keeps 63 characters.
func schemaName(test string) string {
	return "t_" + strings.ToLower(sanitize(test)+"_"+rand.Text())
}

func sanitize(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
		if b.Len() >= 30 {
			break
		}
	}
	return b.String()
}

// OpenFGA returns the base URL in FLYERBASE_TEST_OPENFGA, or skips the test.
func OpenFGA(t testing.TB) string {
	t.Helper()
	return service(t, "FLYERBASE_TEST_OPENFGA")
}

// S3 returns an S3-compatible endpoint and credentials, or skips. CI runs
// SeaweedFS with the access key fbtest and secret fbtestsecret.
func S3(t testing.TB) (endpoint, key, secret string) {
	t.Helper()
	endpoint = service(t, "FLYERBASE_TEST_S3")
	key, secret = os.Getenv("FLYERBASE_TEST_S3_KEY"), os.Getenv("FLYERBASE_TEST_S3_SECRET")
	if key == "" {
		key, secret = "fbtest", "fbtestsecret"
	}
	return endpoint, key, secret
}

// DuckDB is a Python that has the duckdb package: FLYERBASE_TEST_DUCKDB.
func DuckDB(t testing.TB) string {
	t.Helper()
	return service(t, "FLYERBASE_TEST_DUCKDB")
}

// S3Bucket returns the bucket that a test uses. FLYERBASE_TEST_S3_BUCKET names
// one that exists, for a cloud's store where the key may not make buckets;
// ensure makes one with the test's own name otherwise. Other tests, and other
// runs, use the same, so a test puts its keys below a name of its own.
func S3Bucket(t testing.TB, own string, ensure func(bucket string) error) string {
	t.Helper()
	if b := os.Getenv("FLYERBASE_TEST_S3_BUCKET"); b != "" {
		return b
	}
	if err := ensure(own); err != nil {
		t.Fatal(err)
	}
	return own
}

// GoogleFrontEnd puts what Google has in front of Cloud Storage before an S3
// store: it changes Accept-Encoding, and the store then checks the signature
// of what it got. So a client that signs that header is refused, and here also
// one that signs the AWS SDK's own headers. changed counts the requests of S3
// clients, which ask for no encoding.
func GoogleFrontEnd(t testing.TB, endpoint string) (front string, changed func() int) {
	t.Helper()
	store, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	srv := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = store.Scheme, store.Host // the Host header stays, since it is signed
		v := r.In.Header.Get("Accept-Encoding")
		r.Out.Header.Set("Accept-Encoding", v+",gzip(gfe)")
		r.Out.Header.Del("Amz-Sdk-Invocation-Id")
		r.Out.Header.Del("Amz-Sdk-Request")
		if v == "identity" { // and not the gzip that Go's client asks for by itself
			n.Add(1)
		}
	}})
	t.Cleanup(srv.Close)
	return srv.URL, func() int { return int(n.Load()) }
}
