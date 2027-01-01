// Package front serves the environments of a shared cluster under one
// wildcard host. It finds the environment that a host belongs to, forwards the
// request to the right service there, wakes an environment that sleeps, and
// caps what one environment can take (docs/projects.md, "Addresses, and apps
// that sleep").
package front

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Limits caps one environment, in each replica of the front.
type Limits struct {
	// Requests per second, and at once.
	Rate  float64
	Burst int
	// Open is how many requests and connections may be open at a time.
	Open int64
	// BytesPerDay is what an environment may send. A day's worth can go at
	// once, and comes back over the next day.
	BytesPerDay int64
	// Body is the largest request.
	Body int64
}

// DefaultLimits suit a small app.
func DefaultLimits() Limits {
	return Limits{Rate: 50, Burst: 200, Open: 500, BytesPerDay: 1 << 30, Body: 32 << 20}
}

// Server is the front.
type Server struct {
	// Client reads Environments, from a cache, and patches their
	// v1alpha1.LastActiveAnnotation.
	Client client.Client
	// Domain is the wildcard host's: environments are at
	// {label}.{Domain}.
	Domain string
	Limits Limits
	// Touch is how often an environment in use is marked as such. It must be
	// well under the shortest SleepAfter.
	Touch time.Duration
	// Wake is how long a request waits for its environment to start.
	Wake time.Duration
	// Dial connects to a service. Nil means the network.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	once  sync.Once
	proxy *httputil.ReverseProxy
	apps  sync.Map // name of the Environment -> *app
}

// app is what the front keeps for one environment.
type app struct {
	open  atomic.Int64
	rate  *rate.Limiter
	bytes *rate.Limiter

	mu      sync.Mutex
	touched time.Time
	// others is when the rules service and the Auth API last took a connection.
	others time.Time
}

// DefaultEnv is the environment that has its project's name as its label.
const DefaultEnv = "prod"

// Label is the first part of an environment's host name: the project's name
// for the default environment, else {project}--{environment}. No two
// environments share one.
func Label(project, env string) string {
	if env == DefaultEnv && !strings.Contains(project, "--") {
		return project
	}
	return project + "--" + env
}

// split is the other way round.
func split(label string) (project, env string) {
	if i := strings.LastIndex(label, "--"); i >= 0 {
		return label[:i], label[i+2:]
	}
	return label, DefaultEnv
}

// service is where a path goes inside an environment, and the path there: as in
// the chart's edge/routes.yaml, with the queries and batches of the Data API.
func service(path string) (host, rest string) {
	for _, r := range []struct{ prefix, host string }{
		{"/v1/documents/", "flyerbase-data:8080"},
		{"/v1/queues/", "flyerbase-data:8080"},
		{"/v1/topics/", "flyerbase-data:8080"},
		{"/v1/jobs/", "flyerbase-data:8080"},
		{"/v1/messaging/", "flyerbase-messaging:8080"},
		{"/v1/buckets/", "flyerbase-storage:8080"},
		{"/_files/", "flyerbase-storage:8080"}, // storage.SignedPath, where an app keeps its files in NATS,
		{"/v1/sites/", "flyerbase-hosting:8081"},
		{"/v1/flags/", "flyerbase-config:8081"},
		{"/ofrep/", "flyerbase-config:8080"},
	} {
		if strings.HasPrefix(path, r.prefix) {
			return r.host, path
		}
	}
	switch {
	case path == "/v1/query" || path == "/v1/aggregate" || path == "/v1/search" || path == "/v1/batch" || path == "/v1/transactions/commit":
		return "flyerbase-data:8080", path
	// The names of an app's collections, for a console's Data page. The service tells them to
	// operators, workloads and admins only.
	case path == "/v1/collections":
		return "flyerbase-data:8080", path
	case path == "/v1/buckets":
		return "flyerbase-storage:8080", path
	case path == "/v1/listen" || path == "/v1/connect":
		return "flyerbase-realtime:8080", path
	// Not all of /auth/: the service has its metrics on the same port.
	case strings.HasPrefix(path, "/auth/v1/"), strings.HasPrefix(path, "/auth/.well-known/"):
		return "flyerbase-auth:8080", strings.TrimPrefix(path, "/auth")
	}
	return "flyerbase-hosting:8080", path
}

// functionsPath is where an app has its functions.
const functionsPath = "/functions"

// functionsTimeout is a little more than what the functions' own server gives one.
var functionsTimeout = 65 * time.Second

type target struct {
	host, path string
	strip      string // what path lacks of the request's
}

type targetKey struct{}

func (s *Server) init() {
	s.once.Do(func() {
		if s.Dial == nil {
			s.Dial = (&net.Dialer{Timeout: time.Second}).DialContext
		}
		s.proxy = &httputil.ReverseProxy{
			// Services flush what they stream.
			FlushInterval: -1,
			Transport:     &http.Transport{DialContext: s.dialAwake, MaxIdleConnsPerHost: 32, IdleConnTimeout: 30 * time.Second},
			Rewrite: func(r *httputil.ProxyRequest) {
				t := r.In.Context().Value(targetKey{}).(target)
				r.Out.URL.Scheme, r.Out.URL.Host = "http", t.host
				if t.path != r.In.URL.Path {
					r.Out.URL.Path, r.Out.URL.RawPath = t.path, strings.TrimPrefix(r.In.URL.RawPath, t.strip)
				}
				r.Out.Host = r.In.Host
				// The gateway in front has set these, and the services take
				// the last address for the caller's.
				for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host"} {
					if v, ok := r.In.Header[h]; ok {
						r.Out.Header[h] = v
					}
				}
				r.Out.Header.Del("X-Jwt-Payload")
				r.Out.Header.Del("X-Flyerbase-Caller")
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				var tooLarge *http.MaxBytesError
				var dns *net.DNSError
				switch {
				case errors.Is(r.Context().Err(), context.DeadlineExceeded): // only functions have one
					page(w, r, http.StatusGatewayTimeout, "No answer", "This function took too long, or stopped before it answered.", 0)
				case r.Context().Err() != nil:
					// The caller has gone.
				case errors.As(err, &tooLarge):
					page(w, r, http.StatusRequestEntityTooLarge, "Too large", fmt.Sprintf("A request may have at most %d bytes.", tooLarge.Limit), 0)
				case errors.As(err, &dns) && dns.IsNotFound:
					page(w, r, http.StatusNotFound, "Nothing here", "This app has nothing at this address.", 0)
				default:
					slog.WarnContext(r.Context(), "front: forward", "host", r.Host, "err", err)
					page(w, r, http.StatusBadGateway, "No answer", "This app does not answer. Try again in a minute.", 0)
				}
			},
		}
	})
}

// dialAwake connects to a service that may still be starting: until a pod is
// ready, its connections are refused.
func (s *Server) dialAwake(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Wake)
	defer cancel()
	for {
		c, err := s.Dial(ctx, network, addr)
		if err == nil || !starting(err) {
			return c, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func starting(err error) bool {
	var ne net.Error
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.As(err, &ne) && ne.Timeout()
}

// ServeHTTP forwards a request to its environment.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	env := s.find(r)
	if env == nil {
		page(w, r, http.StatusNotFound, "No such app", "There is no app at this address.", 0)
		return
	}
	awake := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionAwake)
	if awake != nil && awake.Status == metav1.ConditionFalse {
		switch awake.Reason {
		case v1alpha1.ReasonPaused:
			page(w, r, http.StatusServiceUnavailable, "Paused", "This app is paused.", 0)
			return
		case v1alpha1.ReasonAwakeHoursUsed:
			page(w, r, http.StatusServiceUnavailable, "Asleep until next month", "This app has used its free hours for this month. Its data is safe.", 0)
			return
		}
	}

	a := s.app(env.Name)
	if !a.rate.Allow() {
		page(w, r, http.StatusTooManyRequests, "Too many requests", "This app gets more requests than it may take. Try again in a moment.", 1)
		return
	}
	if a.bytes.Tokens() < 1 {
		page(w, r, http.StatusTooManyRequests, "Too much traffic", "This app has sent all that it may send for now. Try again later.", 3600)
		return
	}
	if a.open.Add(1) > s.Limits.Open {
		a.open.Add(-1)
		page(w, r, http.StatusTooManyRequests, "Too many connections", "This app has too many open connections. Try again in a moment.", 5)
		return
	}
	defer a.open.Add(-1)
	s.touch(r.Context(), env, a, awake)

	host, path := service(r.URL.Path)
	strip := "/auth"
	if app := env.Spec.App; app != nil && app.Functions != nil && strings.HasPrefix(r.URL.Path, functionsPath+"/") {
		host, path, strip = "flyerbase-app-functions:8080", strings.TrimPrefix(r.URL.Path, functionsPath), functionsPath
	}
	name, port, _ := strings.Cut(host, ":")
	t := target{host: name + "." + subject.Account(env.Spec.Project, env.Spec.Environment) + ".svc.cluster.local.:" + port, path: path, strip: strip}
	// A person gets a page while the app starts. Anything else waits.
	if navigation(r) && !s.up(r.Context(), t.host) {
		if awake != nil && awake.Reason == v1alpha1.ReasonClusterBusy {
			page(w, r, http.StatusServiceUnavailable, "One moment", "Many apps are busy right now. This one is next in line.", 5)
			return
		}
		page(w, r, http.StatusServiceUnavailable, "Waking up", "Nobody has used this app for a while. It starts in a few seconds.", 1)
		return
	}
	if name != "flyerbase-hosting" && name != "flyerbase-auth" && strip != functionsPath {
		s.awaitOthers(r.Context(), a, strings.TrimPrefix(t.host[:strings.LastIndex(t.host, ":")], name), awake != nil && awake.Status == metav1.ConditionFalse)
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, s.Limits.Body)
	}
	ctx := context.WithValue(r.Context(), targetKey{}, t)
	if strip == functionsPath {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, functionsTimeout)
		defer cancel()
	}
	s.proxy.ServeHTTP(&counted{ResponseWriter: w, app: a}, r.WithContext(ctx))
}

// awaitOthers holds a request back while the environment's rules service and its Auth API
// start: the other services ask the one, and get the keys that tokens are checked with from
// the other. They may be up before those, and would refuse a good token. in is what follows a
// service's name in its host.
func (s *Server) awaitOthers(ctx context.Context, a *app, in string, asleep bool) {
	a.mu.Lock()
	recent := time.Since(a.others) < 30*time.Second
	a.mu.Unlock()
	if recent && !asleep {
		return
	}
	for _, other := range []string{"flyerbase-rules" + in + ":8181", "flyerbase-auth" + in + ":8080"} {
		c, err := s.dialAwake(ctx, "tcp", other)
		if err != nil {
			return // the service that asks it says what is wrong
		}
		_ = c.Close()
	}
	a.mu.Lock()
	a.others = time.Now()
	a.mu.Unlock()
}

// find is the environment of the request's host.
func (s *Server) find(r *http.Request) *v1alpha1.Environment {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, ok := strings.CutSuffix(strings.ToLower(host), "."+s.Domain)
	if !ok || label == "" || strings.Contains(label, ".") {
		return nil
	}
	project, name := split(label)
	var env v1alpha1.Environment
	if err := s.Client.Get(r.Context(), client.ObjectKey{Name: project + "-" + name}, &env); err != nil {
		if client.IgnoreNotFound(err) != nil {
			slog.ErrorContext(r.Context(), "front: find the environment", "host", host, "err", err)
		}
		return nil
	}
	// a-b/c and a/b-c have the same object name, and one label each.
	if env.Spec.Project != project || env.Spec.Environment != name || Label(project, name) != label || !env.DeletionTimestamp.IsZero() {
		return nil
	}
	return &env
}

func (s *Server) app(name string) *app {
	if a, ok := s.apps.Load(name); ok {
		return a.(*app)
	}
	perDay := s.Limits.BytesPerDay
	a, _ := s.apps.LoadOrStore(name, &app{
		rate:  rate.NewLimiter(rate.Limit(s.Limits.Rate), s.Limits.Burst),
		bytes: rate.NewLimiter(rate.Limit(float64(perDay)/(24*3600)), int(perDay)),
	})
	return a.(*app)
}

// touch marks the environment as in use, at most once in s.Touch, or right
// away if it sleeps.
func (s *Server) touch(ctx context.Context, env *v1alpha1.Environment, a *app, awake *metav1.Condition) {
	now, every := time.Now(), s.Touch
	if awake != nil && awake.Status == metav1.ConditionFalse {
		every = min(every, 2*time.Second)
	}
	a.mu.Lock()
	recent := now.Sub(a.touched) < every
	if !recent {
		a.touched = now
	}
	a.mu.Unlock()
	if recent {
		return
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.LastActiveAnnotation, now.UTC().Format(time.RFC3339))
	o := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: env.Name}}
	// Not canceled with the request, which others wait for too.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.Client.Patch(ctx, o, client.RawPatch(types.MergePatchType, patch)); err != nil {
		slog.ErrorContext(ctx, "front: mark the environment as in use", "environment", env.Name, "err", err)
		a.mu.Lock()
		a.touched = time.Time{}
		a.mu.Unlock()
	}
}

// Run keeps environments awake that have open connections, such as
// listeners, until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	t := time.NewTicker(s.Touch)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		s.apps.Range(func(name, v any) bool {
			a := v.(*app)
			if a.open.Load() == 0 {
				return true
			}
			var env v1alpha1.Environment
			if err := s.Client.Get(ctx, client.ObjectKey{Name: name.(string)}, &env); err == nil {
				s.touch(ctx, &env, a, nil)
			}
			return true
		})
	}
}

// up reports whether a service takes connections, or doesn't exist, which the
// proxy answers.
func (s *Server) up(ctx context.Context, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c, err := s.Dial(ctx, "tcp", addr)
	if err == nil {
		_ = c.Close()
	}
	return err == nil || !starting(err)
}

// navigation reports whether a person opens a page.
func navigation(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") && r.Header.Get("Upgrade") == ""
}

// counted takes what is sent off the environment's traffic.
type counted struct {
	http.ResponseWriter
	app *app
}

func (c *counted) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.app.sent(n)
	return n, err
}

func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (a *app) sent(n int) {
	// Also past zero: what is on its way is sent, and the next request waits.
	if n > 0 {
		a.bytes.ReserveN(time.Now(), min(n, a.bytes.Burst()))
	}
}

// Hijack hands over the connection of a WebSocket.
func (c *counted) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &countedConn{Conn: conn, app: c.app}, rw, nil
}

type countedConn struct {
	net.Conn
	app *app
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.app.sent(n)
	return n, err
}

//go:embed page.html
var pageHTML string

var pageTemplate = template.Must(template.New("page").Parse(pageHTML))

// page answers for the front itself: a page for people, else problem JSON.
func page(w http.ResponseWriter, r *http.Request, status int, title, text string, retry int) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if retry > 0 {
		h.Set("Retry-After", strconv.Itoa(retry))
	}
	if !navigation(r) {
		h.Set("Content-Type", "application/problem+json")
		// So that a page of another origin can read why.
		h.Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"status":%d,"title":%q,"detail":%q}`+"\n", status, title, text)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, struct {
		Title, Text string
		Refresh     int
	}{title, text, refresh(status, retry)})
}

// refresh is after how many seconds the page loads again: only while an app
// starts.
func refresh(status, retry int) int {
	if status == http.StatusServiceUnavailable {
		return retry
	}
	return 0
}
