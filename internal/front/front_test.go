package front

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

func environment(project, env string, awake ...metav1.Condition) *v1alpha1.Environment {
	return &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: project + "-" + env},
		Spec:   v1alpha1.EnvironmentSpec{Project: project, Environment: env},
		Status: v1alpha1.EnvironmentStatus{Conditions: awake}}
}

func asleep(reason string) metav1.Condition {
	return metav1.Condition{Type: v1alpha1.ConditionAwake, Status: metav1.ConditionFalse, Reason: reason}
}

// cluster is a front before services that say what they were asked.
type cluster struct {
	*httptest.Server
	front  *Server
	down   atomic.Bool  // as while the pods start
	late   atomic.Value // the service that alone still starts, by its name
	client client.Client
}

func newCluster(t *testing.T, limits Limits, envs ...client.Object) *cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := &cluster{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(envs...).Build()}
	to := &atomic.Value{}
	backend := httptest.NewServer(withDialed(to, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_, msg, _ := conn.Read(r.Context())
			_ = conn.Write(r.Context(), websocket.MessageText, append([]byte("got "), msg...))
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		}
		if r.URL.Path == "/hang" {
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/big" {
			_, _ = w.Write(make([]byte, 1000))
			return
		}
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "%s %s host=%s for=%v payload=%q body=%d", r.Context().Value(dialed{}), r.URL.RequestURI(), r.Host, r.Header["X-Forwarded-For"], r.Header.Get("X-Jwt-Payload"), n)
	})))
	t.Cleanup(backend.Close)
	c.front = &Server{Client: c.client, Domain: "apps.test", Limits: limits, Touch: time.Minute, Wake: 5 * time.Second,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "flyerbase-messaging.") {
				return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
			}
			if c.down.Load() || c.lateOne(addr) {
				return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
			}
			to.Store(addr)
			return (&net.Dialer{}).DialContext(ctx, network, backend.Listener.Addr().String())
		}}
	c.Server = httptest.NewServer(c.front)
	t.Cleanup(c.Close)
	return c
}

type dialed struct{}

func withDialed(to *atomic.Value, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, _ := to.Load().(string)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), dialed{}, addr)))
	})
}

func (c *cluster) request(t *testing.T, method, host, path string, body io.Reader, header ...string) (int, string) {
	t.Helper()
	// A connection each, so that each is seen to be dialed.
	c.front.init()
	c.front.proxy.Transport.(*http.Transport).DisableKeepAlives = true
	r, err := http.NewRequest(method, c.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = host
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(b)
}

func (c *cluster) lastActive(t *testing.T, name string) string {
	t.Helper()
	var env v1alpha1.Environment
	if err := c.client.Get(context.Background(), client.ObjectKey{Name: name}, &env); err != nil {
		t.Fatal(err)
	}
	return env.Annotations[v1alpha1.LastActiveAnnotation]
}

func TestRoutes(t *testing.T) {
	c := newCluster(t, DefaultLimits(), environment("shop", "prod"), environment("shop", "dev"), environment("a-b", "c"), environment("x--y", "prod"))
	for _, tt := range []struct{ host, path, want string }{
		{"shop.apps.test", "/", "flyerbase-hosting.fb-shop-prod.svc.cluster.local.:8080 / "},
		{"SHOP.apps.test:443", "/v1/documents/notes/1?x=1", "flyerbase-data.fb-shop-prod.svc.cluster.local.:8080 /v1/documents/notes/1?x=1 "},
		{"shop--dev.apps.test", "/auth/v1/accounts:signUp", "flyerbase-auth.fb-shop-dev.svc.cluster.local.:8080 /v1/accounts:signUp "},
		{"shop--dev.apps.test", "/auth/.well-known/jwks.json", "flyerbase-auth.fb-shop-dev.svc.cluster.local.:8080 /.well-known/jwks.json "},
		{"shop--dev.apps.test", "/auth/metrics", "flyerbase-hosting.fb-shop-dev.svc.cluster.local.:8080 /auth/metrics "},
		{"shop--dev.apps.test", "/auth/v1/users/a%2Fb", "flyerbase-auth.fb-shop-dev.svc.cluster.local.:8080 /v1/users/a%2Fb "},
		{"shop.apps.test", "/v1/query", "flyerbase-data.fb-shop-prod.svc.cluster.local.:8080 /v1/query "},
		{"shop.apps.test", "/v1/collections?parent=a/b", "flyerbase-data.fb-shop-prod.svc.cluster.local.:8080 /v1/collections?parent=a/b"},
		{"shop.apps.test", "/v1/buckets", "flyerbase-storage.fb-shop-prod.svc.cluster.local.:8080 /v1/buckets "},
		{"shop.apps.test", "/_files/up/a%20b.png?sig=1", "flyerbase-storage.fb-shop-prod.svc.cluster.local.:8080 /_files/up/a%20b.png?sig=1"},
		{"shop.apps.test", "/v1/missing", "flyerbase-hosting.fb-shop-prod.svc.cluster.local.:8080 /v1/missing "},
		{"shop--dev.apps.test", "/authors", "flyerbase-hosting.fb-shop-dev.svc.cluster.local.:8080 /authors "},
		{"shop--dev.apps.test", "/v1/sites/www/releases", "flyerbase-hosting.fb-shop-dev.svc.cluster.local.:8081 "},
		{"a-b--c.apps.test", "/v1/listen?q=1", "flyerbase-realtime.fb-a-b-c.svc.cluster.local.:8080 "},
		{"x--y--prod.apps.test", "/", "flyerbase-hosting.fb-x--y-prod.svc.cluster.local.:8080 "},
	} {
		if status, body := c.request(t, "GET", tt.host, tt.path, nil); status != 200 || !strings.HasPrefix(body, tt.want) {
			t.Errorf("%s%s: %d %s, want %s", tt.host, tt.path, status, body, tt.want)
		}
	}
	// Another name for an environment, or a name of none.
	for _, host := range []string{"shop--prod.apps.test", "a--b-c.apps.test", "shop-dev.apps.test", "x--y.apps.test", "nobody.apps.test",
		"apps.test", "www.shop.apps.test", "shop.example.com", "--.apps.test", ".apps.test"} {
		if status, body := c.request(t, "GET", host, "/", nil); status != 404 {
			t.Errorf("%s: %d %s, want 404", host, status, body)
		}
	}
	if status, _ := c.request(t, "GET", "shop.apps.test", "/v1/messaging/tokens", nil); status != 404 {
		t.Errorf("a service that the environment doesn't have: %d, want 404", status)
	}
	// What the gateway says of the caller arrives, and nothing that the
	// services would take for a checked token.
	_, body := c.request(t, "GET", "shop.apps.test", "/", nil, "X-Forwarded-For", "9.9.9.9, 1.2.3.4", "X-Jwt-Payload", "forged")
	if !strings.Contains(body, `host=shop.apps.test for=[9.9.9.9, 1.2.3.4] payload=""`) {
		t.Errorf("forwarded %s", body)
	}
}

// Only an app that has functions has them at /functions/.
func TestFunctionRoutes(t *testing.T) {
	env := environment("shop", "prod")
	env.Spec.App = &v1alpha1.EnvironmentApp{Functions: &v1alpha1.EnvironmentFunctions{Files: []byte("x")}}
	c := newCluster(t, DefaultLimits(), env, environment("plain", "prod"))
	c.late.Store("flyerbase-rules") // they don't ask the rules
	for _, tt := range []struct{ host, path, want string }{
		{"shop.apps.test", "/functions/pay/a%2Fb?x=1", "flyerbase-app-functions.fb-shop-prod.svc.cluster.local.:8080 /pay/a%2Fb?x=1 "},
		{"shop.apps.test", "/functions/pay", "flyerbase-app-functions.fb-shop-prod.svc.cluster.local.:8080 /pay "},
		{"shop.apps.test", "/functions", "flyerbase-hosting.fb-shop-prod.svc.cluster.local.:8080 /functions "},
		{"plain.apps.test", "/functions/pay", "flyerbase-hosting.fb-plain-prod.svc.cluster.local.:8080 /functions/pay "},
	} {
		if status, body := c.request(t, "GET", tt.host, tt.path, nil); status != 200 || !strings.HasPrefix(body, tt.want) {
			t.Errorf("%s%s: %d %s, want %s", tt.host, tt.path, status, body, tt.want)
		}
	}
	// One that stopped without a word, as when it used too much memory.
	defer func(d time.Duration) { functionsTimeout = d }(functionsTimeout)
	functionsTimeout = 50 * time.Millisecond
	if status, _ := c.request(t, "GET", "shop.apps.test", "/functions/hang", nil); status != 504 {
		t.Errorf("no answer from a function: %d, want 504", status)
	}
}

func TestWake(t *testing.T) {
	c := newCluster(t, DefaultLimits(), environment("shop", "prod", asleep(v1alpha1.ReasonIdle)), environment("off", "prod", asleep(v1alpha1.ReasonPaused)),
		environment("spent", "prod", asleep(v1alpha1.ReasonAwakeHoursUsed)))
	c.down.Store(true)
	// A person sees a page that loads itself again.
	status, body := c.request(t, "GET", "shop.apps.test", "/", nil, "Accept", "text/html")
	if status != 503 || !strings.Contains(body, "Waking up") || !strings.Contains(body, `http-equiv="refresh" content="1"`) {
		t.Errorf("%d %s", status, body)
	}
	if c.lastActive(t, "shop-prod") == "" {
		t.Error("the environment isn't marked as in use")
	}
	// A program's request waits, and arrives whole.
	go func() { time.Sleep(300 * time.Millisecond); c.down.Store(false) }()
	if status, body := c.request(t, "POST", "shop.apps.test", "/v1/documents/notes", strings.NewReader("hello")); status != 200 || !strings.HasSuffix(body, "body=5") {
		t.Errorf("%d %s", status, body)
	}
	if status, body := c.request(t, "GET", "shop.apps.test", "/", nil, "Accept", "text/html"); status != 200 {
		t.Errorf("awake: %d %s", status, body)
	}
	for host, want := range map[string]string{"off": "Paused", "spent": "Asleep until next month"} {
		if status, body := c.request(t, "GET", host+".apps.test", "/", nil, "Accept", "text/html"); status != 503 || !strings.Contains(body, want) || strings.Contains(body, "http-equiv") {
			t.Errorf("%s: %d %s", host, status, body)
		}
		if at := c.lastActive(t, host+"-prod"); at != "" {
			t.Errorf("%s was marked as in use at %s", host, at)
		}
	}
	c.front.Wake = 200 * time.Millisecond
	c.down.Store(true)
	if status, _ := c.request(t, "GET", "shop.apps.test", "/v1/documents/notes", nil); status != 502 {
		t.Errorf("one that doesn't start: %d, want 502", status)
	}
}

// lateOne says whether addr is the service that still starts.
func (c *cluster) lateOne(addr string) bool {
	name, _ := c.late.Load().(string)
	return name != "" && strings.HasPrefix(addr, name+".")
}

// The data service may be up before the rules that it asks, and before the Auth API, whose
// keys it checks a token with.
func TestWakeWaitsForOthers(t *testing.T) {
	for _, late := range []string{"flyerbase-rules", "flyerbase-auth"} {
		c := newCluster(t, DefaultLimits(), environment("shop", "prod", asleep(v1alpha1.ReasonIdle)))
		c.late.Store(late)
		if code, _ := c.request(t, "GET", "shop.apps.test", "/", nil); code != http.StatusOK {
			t.Errorf("a page needs no %s: %d", late, code)
		}
		const wait = 300 * time.Millisecond
		time.AfterFunc(wait, func() { c.late.Store("") })
		start := time.Now()
		code, _ := c.request(t, "GET", "shop.apps.test", "/v1/documents/items/1", nil)
		if took := time.Since(start); code != http.StatusOK || took < wait-50*time.Millisecond {
			t.Errorf("%s: %d after %v", late, code, took)
		}
	}
}

func TestLimits(t *testing.T) {
	limits := Limits{Rate: 0.001, Burst: 3, Open: 10, BytesPerDay: 1500, Body: 10}
	c := newCluster(t, limits, environment("shop", "prod"), environment("rival", "prod"), environment("big", "prod"))
	want := func(host, path string, body io.Reader, status int) {
		t.Helper()
		if got, text := c.request(t, "POST", host+".apps.test", path, body); got != status {
			t.Errorf("%s%s: %d %s, want %d", host, path, got, text, status)
		}
	}
	want("shop", "/", strings.NewReader(strings.Repeat("x", 11)), 413)
	want("shop", "/", nil, 200)
	want("shop", "/", nil, 200)
	want("shop", "/", nil, 429)
	want("rival", "/", nil, 200) // has its own share
	want("big", "/big", nil, 200)
	want("big", "/big", nil, 200)
	want("big", "/big", nil, 429)

	limits.Open = 0
	c = newCluster(t, limits, environment("shop", "prod"))
	want("shop", "/", nil, 429)
}

func TestWebSocket(t *testing.T) {
	c := newCluster(t, DefaultLimits(), environment("shop", "prod"))
	c.front.Touch = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, c.URL+"/v1/connect", &websocket.DialOptions{Host: "shop.apps.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	a := c.front.app("shop-prod")
	if n := a.open.Load(); n != 1 {
		t.Errorf("%d open connections, want 1", n)
	}
	// An open connection keeps the environment awake.
	first := c.lastActive(t, "shop-prod")
	run, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = c.front.Run(run) }()
	for c.lastActive(t, "shop-prod") == first {
		if ctx.Err() != nil {
			t.Fatal("the environment isn't marked again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	before := a.bytes.Tokens()
	if err := conn.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := conn.Read(ctx); err != nil || string(msg) != "got hello" {
		t.Errorf("%s, %v", msg, err)
	}
	if a.bytes.Tokens() >= before && before < float64(a.bytes.Burst()) {
		t.Error("what a WebSocket sends isn't counted")
	}
}
