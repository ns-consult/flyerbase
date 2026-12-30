package hosting

import (
	"container/list"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Target is what a host serves.
type Target struct {
	Site    string `json:"site"`
	Channel string `json:"channel"`
}

// Server serves sites. It follows the hosting stream for channel moves and
// keeps manifests and files in memory, which is safe because both are
// immutable once stored.
type Server struct {
	Env Env
	// Hosts maps a host name to the site and channel it serves, such as
	// www.example.com -> {site: www, channel: live}.
	Hosts map[string]Target
	// PreviewDomain, if set, also serves {site}--{channel}.{PreviewDomain}
	// for every site and channel, as preview URLs.
	PreviewDomain string
	// CacheBytes bounds the in-memory file cache. Default 256 MiB.
	CacheBytes int64
	// FunctionURL gives the in-cluster URL of a Function for rewrites, such
	// as http://{name}.fb-demo-dev.svc.cluster.local. Without it, function
	// rewrites answer 502.
	FunctionURL func(name string) string

	mu        sync.RWMutex
	pointers  map[Target]Released
	manifests map[string]*loaded
	proxies   sync.Map // function name -> *httputil.ReverseProxy
	ready     chan struct{}
	once      sync.Once
	files     *lru
	zipped    *zipper // in files too, so that one limit holds for both
}

func (s *Server) init() {
	s.once.Do(func() {
		s.pointers = map[Target]Released{}
		s.manifests = map[string]*loaded{}
		s.ready = make(chan struct{})
		limit := s.CacheBytes
		if limit == 0 {
			limit = 256 << 20
		}
		s.files = newLRU(limit)
		s.zipped = &zipper{files: s.files}
	})
}

// Ready is closed once the server has caught up with the stream.
func (s *Server) Ready() <-chan struct{} {
	s.init()
	return s.ready
}

// Run follows the hosting stream until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	s.init()
	st, err := s.Env.JS.Stream(ctx, s.Env.Stream())
	if err != nil {
		return err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return err
	}
	cons, err := s.Env.JS.OrderedConsumer(ctx, s.Env.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{s.Env.Subject("*", "*")}, DeliverPolicy: jetstream.DeliverLastPerSubjectPolicy})
	if err != nil {
		return err
	}
	caughtUp := info.State.Msgs == 0
	if caughtUp {
		s.closeReady()
	}
	it, err := cons.Messages()
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		it.Stop()
	}()
	for {
		m, err := it.Next()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				return ctx.Err()
			}
			return err
		}
		md, err := m.Metadata()
		if err != nil {
			return err
		}
		if p, err := decode(m.Data(), md.Sequence.Stream); err != nil {
			slog.WarnContext(ctx, "hosting: skipping a pointer that does not decode", "seq", md.Sequence.Stream, "err", err)
		} else {
			s.mu.Lock()
			if t := (Target{p.Site, p.Channel}); p.Removed {
				delete(s.pointers, t)
			} else {
				s.pointers[t] = p.Released
			}
			s.mu.Unlock()
		}
		if !caughtUp && md.NumPending == 0 {
			caughtUp = true
			s.closeReady()
		}
	}
}

func (s *Server) closeReady() {
	select {
	case <-s.ready:
	default:
		close(s.ready)
	}
}

// Resolve maps a request host to a site and channel.
func (s *Server) Resolve(host string) (Target, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if t, ok := s.Hosts[host]; ok {
		return t, true
	}
	if s.PreviewDomain != "" {
		if label, ok := strings.CutSuffix(host, "."+s.PreviewDomain); ok && !strings.Contains(label, ".") {
			if site, channel, ok := strings.Cut(label, "--"); ok && ValidName("site", site) == nil && ValidName("channel", channel) == nil {
				return Target{site, channel}, true
			}
		}
	}
	return Target{}, false
}

func (s *Server) release(t Target) (Released, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.pointers[t]
	return r, ok && !r.ended()
}

// loaded is a release with its config compiled.
type loaded struct {
	*Manifest
	rules *compiled
}

func (s *Server) manifest(ctx context.Context, site, release string) (*loaded, error) {
	key := site + "/" + release
	s.mu.RLock()
	l := s.manifests[key]
	s.mu.RUnlock()
	if l != nil {
		return l, nil
	}
	m, err := s.Env.Manifest(ctx, site, release)
	if err != nil {
		return nil, err
	}
	rules, err := m.Config.compile()
	if err != nil {
		return nil, err
	}
	l = &loaded{m, rules}
	s.mu.Lock()
	s.manifests[key] = l
	s.mu.Unlock()
	return l, nil
}

func (s *Server) file(ctx context.Context, site string, f File) ([]byte, error) {
	if b, ok := s.files.get(f.Hash); ok {
		return b, nil
	}
	b, err := s.Env.Blobs.Get(ctx, s.Env.BlobKey(site, f.Hash))
	if err != nil {
		return nil, err
	}
	s.files.add(f.Hash, b)
	return b, nil
}

// Lookup finds the file for a URL path: the path itself, then
// path.html and path/index.html (index.html for a trailing slash).
func (m *Manifest) Lookup(urlPath string) (string, File, bool) {
	return m.first(candidates(urlPath))
}

// first is the first file of those names that the release has.
func (m *Manifest) first(names []string) (string, File, bool) {
	for _, name := range names {
		if f, ok := m.Files[name]; ok {
			return name, f, true
		}
	}
	return "", File{}, false
}

// candidates are the files that a URL path may mean, the first one that is
// there first.
func candidates(urlPath string) []string {
	p := path.Clean("/" + urlPath)
	if strings.HasSuffix(urlPath, "/") {
		return []string{strings.TrimSuffix(p, "/") + "/index.html"}
	}
	return []string{p, p + ".html", p + "/index.html"}
}

// ServeHTTP serves the site and channel of the request's host.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	select {
	case <-s.ready:
	case <-time.After(10 * time.Second):
		unavailable(w, "starting", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		return
	}
	t, ok := s.Resolve(r.Host)
	if !ok {
		unavailable(w, "no site is hosted here", http.StatusNotFound)
		return
	}
	rel, ok := s.release(t)
	if !ok {
		unavailable(w, "nothing released on this channel yet", http.StatusNotFound)
		return
	}
	m, err := s.manifest(r.Context(), t.Site, rel.Release)
	if err != nil {
		slog.ErrorContext(r.Context(), "hosting: manifest", "site", t.Site, "release", rel.Release, "err", err)
		unavailable(w, "release unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("X-Flyerbase-Release", rel.Release)
	m.answer(w, r, backend{cache: "public, max-age=3600", function: s.proxy, zipped: s.zipped, body: func(f File) ([]byte, error) {
		body, err := s.file(r.Context(), t.Site, f)
		if err != nil {
			slog.ErrorContext(r.Context(), "hosting: file", "site", t.Site, "hash", f.Hash, "err", err)
		}
		return body, err
	}})
}

// backend is what differs between the servers that answer with a release.
type backend struct {
	body     func(f File) ([]byte, error)
	function func(w http.ResponseWriter, r *http.Request, name string)
	zipped   *zipper
	// cache is the Cache-Control of files other than HTML, which the config
	// can change.
	cache string
}

// answer answers a request with the files and rules of a release. The order
// is Firebase Hosting's: the site's Firebase settings, redirects, then exact static files, then pages, which
// trailingSlash may have at another address, then rewrites, then /404.html.
func (m *loaded) answer(w http.ResponseWriter, r *http.Request, b backend) {
	p := path.Clean("/" + r.URL.Path)
	if f, body, ok := m.settings(r.URL.Path); ok {
		m.sendSettings(w, r, b, f, body)
		return
	}
	if loc, code, ok := m.rules.redirect(r, p); ok {
		http.Redirect(w, r, loc, code)
		return
	}
	name, f, ok := m.first(m.rules.files(r))
	if with, applies := m.rules.slash(r); applies && ok && name != p && with != strings.HasSuffix(r.URL.Path, "/") {
		to := url.URL{Path: p, RawQuery: r.URL.RawQuery, ForceQuery: r.URL.ForceQuery}
		if with {
			to.Path += "/"
		}
		// A browser keeps a 301 for good otherwise. Once a release has the
		// setting the other way around, it would go back and forth.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Location", to.String())
		w.WriteHeader(http.StatusMovedPermanently)
		return
	}
	instead := false // whether this is a page in place of a file of another kind
	if !ok && !m.keepsReserved(r.URL.Path) {
		if rw, matched := m.rules.rewrite(p); matched {
			if rw.Function != "" {
				b.function(w, r, rw.Function)
				return
			}
			_, f, ok = m.Lookup(rw.Destination)
			instead = ok && isHTML(f) && namesOtherKind(p)
		}
	}
	if !readsOnly(w, r) {
		return
	}
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
		if f, ok = m.Files["/404.html"]; !ok {
			setCache(w.Header(), "no-cache")
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	h := w.Header()
	if isHTML(f) {
		h.Set("Cache-Control", "no-cache")
	} else {
		h.Set("Cache-Control", b.cache)
	}
	m.rules.header(p, h)
	if status == http.StatusNotFound || instead {
		// The config means the file that belongs here. A later release, or a
		// rollback, can bring it, so nobody may keep this answer in its place.
		setCache(h, "no-cache")
	}
	b.send(w, r, f, status)
}

func isHTML(f File) bool { return strings.HasPrefix(f.ContentType, "text/html") }

// namesOtherKind says whether a path ends like a file that is no page, such as
// /app.js. /orders/17 and /about.html don't.
func namesOtherKind(p string) bool {
	ext := path.Ext(p)
	return len(ext) > 1 && !strings.EqualFold(ext, ".html")
}

// setCache makes value all that an answer says about how long to keep it.
func setCache(h http.Header, value string) {
	for _, k := range []string{"Expires", "CDN-Cache-Control", "Surrogate-Control"} {
		h.Del(k)
	}
	h.Set("Cache-Control", value)
}

// unavailable is an error that says nothing about the site, and that can be over
// a moment later.
func unavailable(w http.ResponseWriter, msg string, code int) {
	setCache(w.Header(), "no-store")
	http.Error(w, msg, code)
}

// readsOnly answers a request that is neither a GET nor a HEAD, and says
// whether it is one of them.
func readsOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// send sends a file, compressed if that makes it smaller and the browser takes
// it so, or the part of it that the request asks for. The other headers are set.
func (b backend) send(w http.ResponseWriter, r *http.Request, f File, status int) {
	h := w.Header()
	whole, small := strconv.Quote(f.Hash), strconv.Quote(gzipKey(f.Hash))
	_, encoded := h["Content-Encoding"]
	maybe := f.Size >= gzipFrom && compressible(f.ContentType) && !encoded
	part, partly := span{}, false
	if status == http.StatusOK {
		if _, ok := h["Accept-Ranges"]; !ok {
			h.Set("Accept-Ranges", "bytes")
		}
		part, partly = askedSpan(r, whole)
	}
	zip := maybe && takesGzip(r.Header)
	if zip && status == http.StatusOK && hasETag(r.Header, small) {
		varyByEncoding(h)
		h.Set("ETag", small)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	// A part is always one of the file as it was deployed.
	zip = zip && !partly
	same := !zip && status == http.StatusOK && hasETag(r.Header, whole)
	if same || partly {
		if made, ok := b.zipped.known(f); maybe && (!ok || made != nil) {
			varyByEncoding(h)
		}
		h.Set("ETag", whole)
	}
	if same {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if partly {
		body, err := b.body(f)
		if err != nil {
			unavailable(w, "file unavailable", http.StatusBadGateway)
			return
		}
		sendSpan(w, f, body, part)
		return
	}
	var body []byte
	var err error
	if maybe {
		// Also for a browser that doesn't take it: only then is it known
		// whether others get something else.
		if body, err = b.zipped.zip(f, b.body); body != nil {
			varyByEncoding(h)
		}
	}
	etag := small
	if !zip || body == nil {
		etag = whole
		if status == http.StatusOK && hasETag(r.Header, whole) && err == nil {
			h.Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if err == nil {
			body, err = b.body(f)
		}
	} else {
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("ETag", etag)
	if err != nil {
		unavailable(w, "file unavailable", http.StatusBadGateway)
		return
	}
	h.Set("Content-Type", f.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

// proxy sends a request to a Function, keeping its path and query.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, fn string) {
	if s.FunctionURL == nil {
		unavailable(w, "function rewrites are not configured", http.StatusBadGateway)
		return
	}
	v, ok := s.proxies.Load(fn)
	if !ok {
		target, err := url.Parse(s.FunctionURL(fn))
		if err != nil {
			slog.ErrorContext(r.Context(), "hosting: function URL", "function", fn, "err", err)
			unavailable(w, "function unavailable", http.StatusBadGateway)
			return
		}
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.SetXForwarded()
				pr.Out.Host = target.Host
			},
			ModifyResponse: func(res *http.Response) error {
				keepApart(res.Header)
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				slog.WarnContext(r.Context(), "hosting: function", "function", fn, "err", err)
				unavailable(w, "function unavailable", http.StatusBadGateway)
			},
		}
		v, _ = s.proxies.LoadOrStore(fn, rp)
	}
	v.(*httputil.ReverseProxy).ServeHTTP(w, r)
}

// keepApart keeps a function's answer to one person from others, where the function
// doesn't say itself how it may be kept, or gives the person a cookie.
func keepApart(h http.Header) {
	switch {
	case len(h.Values("Set-Cookie")) > 0:
		setCache(h, "private, no-cache")
	case strings.Join(h.Values("Cache-Control"), "") == "":
		h.Set("Cache-Control", "private")
	}
}

// lru is a byte-bounded cache of file bodies by hash.
type lru struct {
	mu    sync.Mutex
	limit int64
	size  int64
	order *list.List
	items map[string]*list.Element
}

type lruItem struct {
	key  string
	body []byte
}

func newLRU(limit int64) *lru {
	return &lru{limit: limit, order: list.New(), items: map[string]*list.Element{}}
}

func (c *lru) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		c.order.MoveToFront(e)
		return e.Value.(*lruItem).body, true
	}
	return nil, false
}

func (c *lru) add(key string, body []byte) {
	if int64(len(body)) > c.limit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[key]; ok {
		return
	}
	c.items[key] = c.order.PushFront(&lruItem{key, body})
	c.size += int64(len(body))
	for c.size > c.limit {
		e := c.order.Back()
		it := e.Value.(*lruItem)
		c.order.Remove(e)
		delete(c.items, it.key)
		c.size -= int64(len(it.body))
	}
}
