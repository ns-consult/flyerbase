package hosting

import (
	"container/list"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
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

	mu        sync.RWMutex
	pointers  map[Target]Released
	manifests map[string]*Manifest
	ready     chan struct{}
	once      sync.Once
	files     *lru
}

func (s *Server) init() {
	s.once.Do(func() {
		s.pointers = map[Target]Released{}
		s.manifests = map[string]*Manifest{}
		s.ready = make(chan struct{})
		limit := s.CacheBytes
		if limit == 0 {
			limit = 256 << 20
		}
		s.files = newLRU(limit)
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
			slog.Warn("hosting: skipping a pointer that does not decode", "seq", md.Sequence.Stream, "err", err)
		} else {
			s.mu.Lock()
			s.pointers[Target{p.Site, p.Channel}] = p.Released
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
	return r, ok
}

func (s *Server) manifest(ctx context.Context, site, release string) (*Manifest, error) {
	key := site + "/" + release
	s.mu.RLock()
	m := s.manifests[key]
	s.mu.RUnlock()
	if m != nil {
		return m, nil
	}
	m, err := s.Env.Manifest(ctx, site, release)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.manifests[key] = m
	s.mu.Unlock()
	return m, nil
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
	p := path.Clean("/" + urlPath)
	var candidates []string
	if strings.HasSuffix(urlPath, "/") {
		candidates = []string{strings.TrimSuffix(p, "/") + "/index.html"}
	} else {
		candidates = []string{p, p + ".html", p + "/index.html"}
	}
	for _, c := range candidates {
		if f, ok := m.Files[c]; ok {
			return c, f, true
		}
	}
	return "", File{}, false
}

// ServeHTTP serves GET and HEAD for the site and channel of the host.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	select {
	case <-s.ready:
	case <-time.After(10 * time.Second):
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		return
	}
	t, ok := s.Resolve(r.Host)
	if !ok {
		http.Error(w, "no site is hosted here", http.StatusNotFound)
		return
	}
	rel, ok := s.release(t)
	if !ok {
		http.Error(w, "nothing released on this channel yet", http.StatusNotFound)
		return
	}
	m, err := s.manifest(r.Context(), t.Site, rel.Release)
	if err != nil {
		slog.Error("hosting: manifest", "site", t.Site, "release", rel.Release, "err", err)
		http.Error(w, "release unavailable", http.StatusBadGateway)
		return
	}
	status := http.StatusOK
	_, f, ok := m.Lookup(r.URL.Path)
	if !ok {
		status = http.StatusNotFound
		if f, ok = m.Files["/404.html"]; !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	h := w.Header()
	h.Set("X-Flyerbase-Release", rel.Release)
	etag := strconv.Quote(f.Hash)
	h.Set("ETag", etag)
	if strings.HasPrefix(f.ContentType, "text/html") {
		h.Set("Cache-Control", "no-cache")
	} else {
		h.Set("Cache-Control", "public, max-age=3600")
	}
	if status == http.StatusOK && r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body, err := s.file(r.Context(), t.Site, f)
	if err != nil {
		slog.Error("hosting: file", "site", t.Site, "hash", f.Hash, "err", err)
		http.Error(w, "file unavailable", http.StatusBadGateway)
		return
	}
	h.Set("Content-Type", f.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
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
