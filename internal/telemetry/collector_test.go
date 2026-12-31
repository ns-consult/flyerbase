package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// backend plays the service outside the cluster. It remembers what arrived, and with
// which Authorization.
type backend struct {
	*httptest.Server
	mu           sync.Mutex
	spans        map[string]map[string]string // span's name -> its resource's attributes
	metrics      map[string]map[string]string
	auth         []string
	biggestBatch int
}

func newBackend(t *testing.T) *backend {
	b := &backend{spans: map[string]map[string]string{}, metrics: map[string]map[string]string{}}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" { // Google's sign-in
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"from-google","token_type":"Bearer","expires_in":3600}`))
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			body = z
		}
		raw, err := io.ReadAll(body)
		if err != nil {
			t.Error(err)
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if a := r.Header.Get("Authorization"); !slices.Contains(b.auth, a) {
			b.auth = append(b.auth, a)
		}
		switch r.URL.Path {
		case "/otlp/v1/traces":
			var m coltrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(raw, &m); err != nil {
				t.Error(err)
			}
			n := 0
			for _, rs := range m.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					n += len(ss.Spans)
					for _, s := range ss.Spans {
						b.spans[s.Name] = attrs(rs.Resource.Attributes)
					}
				}
			}
			b.biggestBatch = max(b.biggestBatch, n)
		case "/otlp/v1/metrics":
			var m colmetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(raw, &m); err != nil {
				t.Error(err)
			}
			for _, rm := range m.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					for _, x := range sm.Metrics {
						b.metrics[x.Name] = attrs(rm.Resource.Attributes)
					}
				}
			}
		default:
			t.Errorf("the backend was asked for %s", r.URL.Path)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

func attrs(kvs []*commonpb.KeyValue) map[string]string {
	m := map[string]string{}
	for _, kv := range kvs {
		m[kv.Key] = kv.Value.GetStringValue()
	}
	return m
}

// The collector of deploy/observability/collector and the one for Google Cloud, as the
// programs that they are, take what a service sends and give it to a backend.
// hack/check-collector.sh gets the programs and runs this.
func TestCollector(t *testing.T) {
	plain, google := os.Getenv("FLYERBASE_TEST_COLLECTOR"), os.Getenv("FLYERBASE_TEST_COLLECTOR_GOOGLE")
	if plain == "" || google == "" {
		t.Skip("hack/check-collector.sh sets FLYERBASE_TEST_COLLECTOR and FLYERBASE_TEST_COLLECTOR_GOOGLE")
	}
	for name, c := range map[string]struct {
		program, dir, auth string
		env                func(*backend) []string
		want               map[string]string
	}{
		"any backend": {plain, "collector", "Basic abc=", func(b *backend) []string {
			return []string{"BACKEND_ENDPOINT=" + b.URL + "/otlp", "BACKEND_AUTHORIZATION=Basic abc="}
		}, nil},
		"Google Cloud": {google, "collector-google-cloud", "Bearer from-google", func(b *backend) []string {
			return []string{"BACKEND_ENDPOINT=" + b.URL + "/otlp", "GOOGLE_CLOUD_PROJECT=my-project", "GOOGLE_APPLICATION_CREDENTIALS=" + googleKey(t, b.URL+"/token")}
		}, map[string]string{"gcp.project_id": "my-project"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBackend(t)
			endpoint := startCollector(t, c.program, c.dir, c.env(b))
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
			t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			shutdown, err := Setup(ctx, "flyerbase-data")
			if err != nil {
				t.Fatal(err)
			}
			hits, _ := otel.GetMeterProvider().Meter("test").Int64Counter("flyerbase.test.hits")
			hits.Add(ctx, 3)
			for i := range 450 {
				_, span := otel.GetTracerProvider().Tracer("test").Start(ctx, fmt.Sprintf("span-%d", i))
				span.End()
			}
			if err := shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			for {
				b.mu.Lock()
				done := len(b.spans) == 450 && b.metrics["flyerbase.test.hits"] != nil
				b.mu.Unlock()
				if done {
					break
				}
				if ctx.Err() != nil {
					t.Fatalf("%d of 450 spans and the metrics %v arrived", len(b.spans), b.metrics)
				}
				time.Sleep(50 * time.Millisecond)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			for what, got := range map[string]map[string]string{"span": b.spans["span-0"], "metric": b.metrics["flyerbase.test.hits"]} {
				if got["service.name"] != "flyerbase-data" {
					t.Errorf("%s: service.name is %q", what, got["service.name"])
				}
				for k, v := range c.want {
					if got[k] != v {
						t.Errorf("%s: %s is %q, want %q", what, k, got[k], v)
					}
				}
			}
			if len(b.auth) != 1 || b.auth[0] != c.auth {
				t.Errorf("Authorization %q, want %q", b.auth, c.auth)
			}
			if b.biggestBatch > 200 {
				t.Errorf("%d spans at once; Google Cloud takes 200", b.biggestBatch)
			}
		})
	}
}

// startCollector runs the collector with the files of deploy/observability/{dir}. What
// needs a cluster is left out: e2e has that part.
func startCollector(t *testing.T, program, dir string, env []string) string {
	t.Helper()
	root := filepath.Join("..", "..", "deploy", "observability")
	files := map[string]string{"collector.yml": filepath.Join(root, "collector", "collector.yml"), "backend.yml": filepath.Join(root, dir, "backend.yml")}
	otlp, health := freeAddr(t), freeAddr(t)
	args := []string{}
	tmp := t.TempDir()
	for _, name := range []string{"collector.yml", "backend.yml"} {
		raw, err := os.ReadFile(files[name])
		if err != nil {
			t.Fatal(err)
		}
		s := strings.NewReplacer(
			"0.0.0.0:4318", otlp, "0.0.0.0:13133", health, "0.0.0.0:4317", "127.0.0.1:0",
			"k8s_attributes, ", "", "resource_detection, ", "",
		).Replace(string(raw))
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--config="+filepath.Join(tmp, name))
	}
	var out bytes.Buffer
	cmd := exec.Command(program, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		<-exited
		if t.Failed() {
			t.Logf("the collector said:\n%s", out.String())
		}
	})
	for range 600 {
		select {
		case <-exited:
			t.Fatal("the collector ended")
		default:
		}
		if resp, err := http.Get("http://" + health); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "http://" + otlp
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the collector isn't ready")
	return ""
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// googleKey writes the key file of a service account that signs in at tokenURL.
func googleKey(t *testing.T, tokenURL string) string {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "my-project", "client_email": "collector@my-project.iam.gserviceaccount.com",
		"private_key_id": "k1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": tokenURL,
	})
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
