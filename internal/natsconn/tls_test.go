package natsconn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert, key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue writes a server certificate for names to dir.
func (ca testCA) issue(t *testing.T, dir string, serial int64, names ...string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*pem.Block{"tls.crt": {Type: "CERTIFICATE", Bytes: der}, "tls.key": {Type: "PRIVATE KEY", Bytes: kder}} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// tlsServer runs NATS with the certificate in dir and returns its URL.
func tlsServer(t *testing.T, dir, extra string) (*server.Server, string) {
	t.Helper()
	conf := filepath.Join(dir, "nats.conf")
	if err := os.WriteFile(conf, fmt.Appendf(nil, "listen: \"127.0.0.1:-1\"\njetstream { store_dir: %q }\n%s\n", filepath.Join(dir, "js"), extra), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	opts.NoLog, opts.NoSigs = true, true
	s, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(s.Shutdown)
	return s, fmt.Sprintf("nats://localhost:%d", s.Addr().(*net.TCPAddr).Port)
}

func tlsBlock(dir string) string {
	return fmt.Sprintf("tls { cert_file: %q, key_file: %q }", filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
}

func TestTLSVerifiesTheServer(t *testing.T) {
	ca, other := newCA(t), newCA(t)
	dir := t.TempDir()
	ca.issue(t, dir, 2, "localhost")
	_, url := tlsServer(t, dir, tlsBlock(dir))

	wrong := t.TempDir()
	ca.issue(t, wrong, 3, "somebody-else")
	_, wrongURL := tlsServer(t, wrong, tlsBlock(wrong))
	_, plainURL := tlsServer(t, t.TempDir(), "")

	t.Setenv(CAEnv, ca.pem)
	nc, err := Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := nc.TLSConnectionState(); err != nil || len(st.VerifiedChains) == 0 {
		t.Fatalf("the connection is not verified TLS: %v", err)
	}
	nc.Close()

	refuse := func(name, url string) error {
		t.Helper()
		nc, err := Connect(url)
		if err == nil {
			nc.Close()
			t.Fatalf("%s: connected", name)
		}
		return err
	}
	_ = refuse("a certificate for another name", wrongURL)
	if err := refuse("a server without TLS", plainURL); !errors.Is(err, nats.ErrSecureConnWanted) {
		t.Fatalf("a server without TLS: %v", err)
	}
	t.Setenv(CAEnv, other.pem)
	_ = refuse("a certificate of another CA", url)
	t.Setenv(CAEnv, "")
	_ = refuse("a client without the CA", url)
}

// The Environment controller dials each server by its address.
func TestTLSServerName(t *testing.T) {
	ca := newCA(t)
	dir := t.TempDir()
	ca.issue(t, dir, 2, "nats.example")
	_, url := tlsServer(t, dir, tlsBlock(dir))
	url = strings.Replace(url, "localhost", "127.0.0.1", 1)
	t.Setenv(CAEnv, ca.pem)
	for name, ok := range map[string]bool{"nats.example": true, "other.example": false, "": false} {
		opt, err := TLS(name)
		if err != nil {
			t.Fatal(err)
		}
		nc, err := nats.Connect(url, opt)
		if (err == nil) != ok {
			t.Errorf("server name %q: %v", name, err)
		}
		if err == nil {
			nc.Close()
		}
	}
}

func TestTLSSettings(t *testing.T) {
	ca := newCA(t)
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"both":         {CAEnv: ca.pem, CAFileEnv: file},
		"garbage":      {CAEnv: "not a certificate"},
		"garbage file": {CAFileEnv: file},
		"no file":      {CAFileEnv: file + ".missing"},
	} {
		if _, err := tlsFromEnv(func(k string) string { return env[k] }, ""); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// Certificates change while a service writes: first the server's, then the
// CA. Every write that was acknowledged is in the stream afterwards.
func TestTLSRotation(t *testing.T) {
	ca, next := newCA(t), newCA(t)
	dir := t.TempDir()
	ca.issue(t, dir, 2, "localhost")
	s, url := tlsServer(t, dir, tlsBlock(dir))
	caFile := filepath.Join(dir, "ca.crt")
	trust := func(pems ...string) {
		t.Helper()
		if err := os.WriteFile(caFile, []byte(strings.Join(pems, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	trust(ca.pem)
	t.Setenv(CAFileEnv, caFile)

	reconnected := make(chan struct{}, 10)
	nc, err := Connect(url, nats.MaxReconnects(-1), nats.ReconnectWait(10*time.Millisecond),
		nats.ReconnectHandler(func(*nats.Conn) { reconnected <- struct{}{} }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "S", Subjects: []string{"s"}})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	acked := map[uint64]string{}
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			c, cancel := context.WithTimeout(ctx, time.Second)
			body := fmt.Sprint(i)
			if ack, err := js.Publish(c, "s", []byte(body)); err == nil {
				acked[ack.Sequence] = body
			}
			cancel()
		}
	})
	// rotate has the server take what is on disk, then drops the client, which
	// has to come back over the new certificate.
	rotate := func(serial int64) {
		t.Helper()
		if err := s.Reload(); err != nil {
			t.Fatal(err)
		}
		if err := nc.ForceReconnect(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-reconnected:
		case <-time.After(10 * time.Second):
			t.Fatalf("no connection over certificate %d: %v", serial, nc.LastError())
		}
		cs, err := nc.TLSConnectionState()
		if err != nil {
			t.Fatal(err)
		}
		if got := cs.PeerCertificates[0].SerialNumber.Int64(); got != serial {
			t.Fatalf("certificate %d, want %d", got, serial)
		}
		if v, err := s.Varz(nil); err != nil || !v.TLSCertNotAfter.Equal(cs.PeerCertificates[0].NotAfter) { // hack/e2e.sh reads it
			t.Fatalf("varz says the certificate ends %v, not %v: %v", v.TLSCertNotAfter, cs.PeerCertificates[0].NotAfter, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ca.issue(t, dir, 3, "localhost")
	rotate(3)
	trust(ca.pem, next.pem)
	next.issue(t, dir, 4, "localhost")
	rotate(4)
	trust(next.pem)
	rotate(4)
	close(stop)
	wg.Wait()

	if len(acked) == 0 {
		t.Fatal("nothing was written")
	}
	for seq, body := range acked {
		m, err := st.GetMsg(ctx, seq)
		if err != nil || string(m.Data) != body {
			t.Fatalf("acknowledged write %s at %d is lost: %v", body, seq, err)
		}
	}
}
