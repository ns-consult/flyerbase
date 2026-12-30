package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Cache keeps the current revision of every set in an env, for flagd to
// poll. Run fills it from the config stream and keeps it current.
type Cache struct {
	Env Env

	mu    sync.RWMutex
	sets  map[string]Updated
	ready chan struct{}
	once  sync.Once
}

func (c *Cache) init() {
	c.once.Do(func() {
		c.sets = map[string]Updated{}
		c.ready = make(chan struct{})
	})
}

// Ready is closed once the cache has caught up with the stream.
func (c *Cache) Ready() <-chan struct{} {
	c.init()
	return c.ready
}

// Get returns a set's current revision.
func (c *Cache) Get(set string) (Updated, bool) {
	c.init()
	c.mu.RLock()
	defer c.mu.RUnlock()
	u, ok := c.sets[set]
	return u, ok
}

// Run reads the last revision of each set, then every new one, until ctx
// ends.
func (c *Cache) Run(ctx context.Context) error {
	c.init()
	st, err := c.Env.JS.Stream(ctx, c.Env.Stream())
	if err != nil {
		return err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return err
	}
	cons, err := c.Env.JS.OrderedConsumer(ctx, c.Env.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{c.Env.Subject("*")}, DeliverPolicy: jetstream.DeliverLastPerSubjectPolicy})
	if err != nil {
		return err
	}
	caughtUp := info.State.Msgs == 0
	if caughtUp {
		close(c.ready)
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
		if r, err := decode(m.Data(), md.Sequence.Stream); err != nil {
			slog.WarnContext(ctx, "config: skipping a revision that does not decode", "seq", md.Sequence.Stream, "err", err)
		} else {
			c.mu.Lock()
			c.sets[r.Set] = r.Updated
			c.mu.Unlock()
		}
		if !caughtUp && md.NumPending == 0 {
			caughtUp = true
			close(c.ready)
		}
	}
}

// readyWait bounds how long a sync request waits for the cache.
const readyWait = 30 * time.Second

// SyncHandler serves GET /v1/sets/{set}: the set's flags, the document
// flagd's http sync provider polls. The ETag is the revision. A set with no
// revision yet is served as {"flags":{}}.
func (c *Cache) SyncHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sets/{set}", func(w http.ResponseWriter, r *http.Request) {
		// flagd exits when a source fails, so wait for the cache to catch
		// up, and serve a set that was never published as an empty one.
		select {
		case <-c.Ready():
		case <-r.Context().Done():
			return
		case <-time.After(readyWait):
			http.Error(w, "catching up with the config stream", http.StatusServiceUnavailable)
			return
		}
		u, ok := c.Get(r.PathValue("set"))
		if !ok {
			u = Updated{Revision: "empty", Flags: json.RawMessage(`{"flags":{}}`)}
		}
		etag := strconv.Quote(u.Revision)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(u.Flags)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-c.Ready():
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "catching up", http.StatusServiceUnavailable)
		}
	})
	return mux
}

// ContextKey is the evaluation context attribute the proxy owns. Rules in
// targeting can use flyerbase.uid, flyerbase.authType and flyerbase.roles
// and trust them, because a value a client sends is replaced.
const ContextKey = "flyerbase"

// Proxy serves the OpenFeature Remote Evaluation Protocol (OFREP) in front
// of flagd. It verifies the caller and rewrites each request's evaluation
// context: a signed-in caller's targetingKey becomes their uid, and
// ContextKey carries who they are. Guests keep the targetingKey they send,
// which keeps percentage rollouts sticky per device.
type Proxy struct {
	// Flagd is flagd's OFREP address, such as http://127.0.0.1:8016.
	Flagd *url.URL
	Auth  caller.Authenticator
}

// Handler serves /ofrep/.
func (p *Proxy) Handler() http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(p.Flagd)
			r.Out.Header.Del(caller.PayloadHeader)
			r.Out.Header.Del("Authorization")
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ofrep/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/ofrep/v1/evaluate/flags") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		pr, err := p.Auth.Principal(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"errorCode": "INVALID_TOKEN", "errorDetails": "invalid token"})
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"errorCode": "PARSE_ERROR", "errorDetails": "body too large"})
			return
		}
		out, err := Rewrite(body, pr)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"errorCode": "PARSE_ERROR", "errorDetails": err.Error()})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(out))
		r.ContentLength = int64(len(out))
		r.Header.Set("Content-Length", strconv.Itoa(len(out)))
		rp.ServeHTTP(w, r)
	})
	return mux
}

// Rewrite sets an OFREP request body's evaluation context from p.
func Rewrite(body []byte, p caller.Principal) ([]byte, error) {
	var req map[string]any
	if len(bytes.TrimSpace(body)) == 0 {
		req = map[string]any{}
	} else if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("body is not a JSON object")
	}
	ctx, _ := req["context"].(map[string]any)
	if ctx == nil {
		ctx = map[string]any{}
	}
	who := map[string]any{"authType": string(p.AuthType)}
	if p.AuthType != event.AuthUnauthenticated {
		ctx["targetingKey"] = p.ID
		who["uid"] = p.ID
		roles := make([]any, len(p.Roles))
		for i, r := range p.Roles {
			roles[i] = r
		}
		who["roles"] = roles
		if p.OnBehalfOf != "" {
			who["onBehalfOf"] = p.OnBehalfOf
		}
	}
	ctx[ContextKey] = who
	req["context"] = ctx
	return json.Marshal(req)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
