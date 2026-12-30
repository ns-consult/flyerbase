package vectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Embedder turns texts into vectors, in order.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Indexer keeps one Spec's generation up to date with the commit log.
type Indexer struct {
	JS    jetstream.JetStream
	Scope subject.Scope
	Store *Store
	Spec  Spec
	Embed Embedder
	// MaxBatch bounds one pass (and one embed call). Default 100, the
	// model gateway's limit.
	MaxBatch int
	Logger   *slog.Logger
	// OnApplied, if set, is called after each committed pass with the
	// highest sequence applied and how many texts were embedded.
	OnApplied func(seq uint64, embedded int)
	// Shard, when its N is above 1, indexes that shard's stream of a
	// sharded database (ADR-0013). Run one indexer per shard and Spec.
	// The generation's applied sequence is then not recorded: it is a
	// sequence of one stream (Store.Applied reads 0).
	Shard subject.Shard
}

func (ix *Indexer) sharded() bool { return ix.Shard.N > 1 }

// Run indexes until ctx is done.
func (ix *Indexer) Run(ctx context.Context) error {
	if ix.MaxBatch == 0 {
		ix.MaxBatch = 100
	}
	log := ix.Logger
	if log == nil {
		log = slog.Default()
	}
	if err := ix.Store.Migrate(ctx, ix.Spec); err != nil {
		return err
	}
	cons, err := ix.consumer(ctx)
	if err != nil {
		return err
	}
	in := commitlog.NewQueue(2 * ix.MaxBatch)
	cc, err := cons.Consume(func(m jetstream.Msg) { in.Put(ctx, m) }, commitlog.PullAtMost(ix.JS, ix.MaxBatch))
	if err != nil {
		return fmt.Errorf("vectors: consume: %w", err)
	}
	defer cc.Stop()
	backoff := time.Second
	for {
		var msgs []jetstream.Msg
		held := 0
		select {
		case m := <-in.C():
			msgs, held = append(msgs, m), in.Took(m)
		case <-ctx.Done():
			return nil
		}
	drain:
		for len(msgs) < ix.MaxBatch && held < commitlog.MaxHeld {
			select {
			case m := <-in.C():
				msgs, held = append(msgs, m), held+in.Took(m)
			default:
				break drain
			}
		}
		var rows []row
		var last uint64
		for _, m := range msgs {
			md, err := m.Metadata()
			if err != nil {
				continue
			}
			last = max(last, md.Sequence.Stream)
			r, err := ix.row(m.Subject(), m.Data(), md.Sequence.Stream)
			if err != nil {
				log.ErrorContext(ctx, "vectors: skipping event", "seq", md.Sequence.Stream, "subject", m.Subject(), "err", err)
				continue
			}
			rows = append(rows, r)
		}
		recorded := last
		if ix.sharded() {
			recorded = 0
		}
		n, err := ix.Store.apply(ctx, ix.Spec, latest(rows), recorded, func(texts []string) ([][]float32, error) {
			return ix.Embed.Embed(ctx, texts)
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// The gateway may be down or over its limits: wait, then the
			// same events come again.
			log.WarnContext(ctx, "vectors: pass failed, will retry", "spec", ix.Spec.ID(), "err", err, "n", len(msgs))
			for _, m := range msgs {
				_ = m.NakWithDelay(backoff)
			}
			backoff = min(2*backoff, time.Minute)
			continue
		}
		backoff = time.Second
		_ = msgs[len(msgs)-1].Ack() // AckAll
		if ix.OnApplied != nil {
			ix.OnApplied(last, n)
		}
	}
}

func (ix *Indexer) row(subj string, raw []byte, seq uint64) (row, error) {
	_, path, err := subject.ParseDocument(subj)
	if err != nil {
		return row{}, err
	}
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return row{}, err
	}
	r := row{path: path, seq: int64(seq)} //nolint:gosec // sequences fit
	if event.Removes(ev.Type) {
		return r, nil
	}
	var data event.DocumentData
	if len(ev.Data) > 0 {
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return row{}, err
		}
	}
	r.text = ix.Spec.Text(data.New)
	return r, nil
}

// consumer is the generation's durable consumer over the collection's
// documents, from the start of the log.
func (ix *Indexer) consumer(ctx context.Context) (jetstream.Consumer, error) {
	stream := ix.Scope.Stream()
	if ix.sharded() {
		stream = ix.Shard.Stream()
	}
	cons, err := ix.JS.Consumer(ctx, stream, ix.Spec.Durable())
	if err == nil {
		return cons, nil
	}
	if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("vectors: consumer: %w", err)
	}
	pattern := ix.Spec.Collection + "/{id}"
	filter, err := ix.Scope.DocumentPattern(pattern)
	if ix.sharded() {
		filter, err = ix.Shard.DocumentPattern(pattern)
	}
	if err != nil {
		return nil, err
	}
	return ix.JS.CreateConsumer(ctx, stream, jetstream.ConsumerConfig{
		Durable: ix.Spec.Durable(), AckPolicy: jetstream.AckAllPolicy, DeliverPolicy: jetstream.DeliverAllPolicy,
		FilterSubject: filter, MaxAckPending: 1000, AckWait: 2 * time.Minute,
	})
}

// GatewayEmbedder calls the model gateway's POST /v1/embed: task document
// for indexing (Model), task query for search (EmbedQuery).
type GatewayEmbedder struct {
	// URL is the gateway's base URL, such as http://flyerbase-modelgw:8080.
	URL   string
	Model string
	HTTP  *http.Client
	// Auth sets the caller's credentials on each request (a workload token).
	Auth func(*http.Request) error
}

// Embed implements Embedder.
func (g *GatewayEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return g.embed(ctx, g.Model, "document", texts)
}

// EmbedQuery embeds search text with model (task query), for the Data
// API's search.
func (g *GatewayEmbedder) EmbedQuery(ctx context.Context, model, text string) ([]float32, error) {
	out, err := g.embed(ctx, model, "query", []string{text})
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("model gateway: %d vectors for 1 text", len(out))
	}
	return out[0], nil
}

func (g *GatewayEmbedder) embed(ctx context.Context, model, task string, texts []string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"model": model, "input": texts, "task": task})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(g.URL, "/")+"/v1/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if g.Auth != nil {
		if err := g.Auth(req); err != nil {
			return nil, err
		}
	}
	hc := g.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		_ = json.Unmarshal(raw, &e)
		return nil, fmt.Errorf("model gateway: %s: %s", res.Status, e.Error)
	}
	var out struct {
		Vectors [][]float32 `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out.Vectors, nil
}
