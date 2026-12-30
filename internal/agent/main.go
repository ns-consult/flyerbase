package agent

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// Main is an agent program's main: flyerbase-agent calls it with no custom
// tools; a program that brings its own tools (the agent's code, in the
// agent's pod) passes them. It serves the CloudEvents the trigger
// dispatcher delivers and runs a session for each.
//
//	PROGRAM -agent agent.yaml [-candidate next.yaml -rollouts-bucket B] ...
//	PROGRAM revision agent.yaml   prints the agent's revision
//	PROGRAM replay -agent agent.yaml -candidate next.yaml -stream S -since 24h
//	                              replays past triggers through both, in shadow
func Main(custom Custom) {
	var err error
	switch {
	case len(os.Args) == 3 && os.Args[1] == "revision":
		var a *v1alpha1.Agent
		if a, err = v1alpha1.LoadAgent(os.Args[2]); err == nil {
			fmt.Println(a.Revision())
		}
	case len(os.Args) > 1 && os.Args[1] == "replay":
		err = replayMain(custom, os.Args[2:])
	default:
		telemetry.Logs("flyerbase-agent")
		err = serve(custom, os.Args[1:])
	}
	if err != nil {
		slog.Error("agent", "err", err)
		os.Exit(1)
	}
}

type files []string

func (f *files) String() string     { return strings.Join(*f, ",") }
func (f *files) Set(v string) error { *f = append(*f, v); return nil }

// options are the flags every mode shares.
type options struct {
	fs                              *flag.FlagSet
	file                            *string
	candidates                      files
	natsURL, project, env           *string
	dataURL, storageURL, gatewayURL *string
	authURL, saToken, toolsURL      *string
	approvals                       *string
	swarm                           *string
	replicas                        *int
}

func newOptions(name string) *options {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	o := &options{fs: fs,
		file:       fs.String("agent", "/etc/flyerbase/agent/agent.yaml", "Agent manifest (the stable revision)"),
		natsURL:    fs.String("nats", nats.DefaultURL, "NATS URL"),
		project:    fs.String("project", "demo", "project"),
		env:        fs.String("env", "dev", "environment"),
		dataURL:    fs.String("data", "http://flyerbase-data", "Data API base URL"),
		storageURL: fs.String("storage", "http://flyerbase-storage", "Storage API base URL"),
		gatewayURL: fs.String("gateway", "http://flyerbase-modelgw", "model gateway base URL"),
		authURL:    fs.String("auth", "http://flyerbase-auth", "Auth API base URL"),
		saToken:    fs.String("sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience: the Auth API)"),
		toolsURL:   fs.String("tools-url", "", "tool proxy (flyerbase-tools) base URL; MCP tools go through it, with a rules decision per call. Empty: connect to MCP servers directly"),
		approvals:  fs.String("approvals", DefaultApprovals, "collection holding approvals of risk: high tool calls"),
		replicas:   fs.Int("replicas", 1, "agents stream replicas"),
		swarm:      fs.String("swarm", "", "Swarm manifest the agent is a member of: grants the board tools swarm.post, swarm.claim, swarm.complete, swarm.release and swarm.heartbeat (and swarm.plan to its lead, swarm.verify to its verifier), and caps hops at its maxHops"),
	}
	fs.Var(&o.candidates, "candidate", "another revision's Agent manifest (repeatable)")
	return o
}

// runtimes loads the stable manifest and every candidate.
func (o *options) runtimes(ctx context.Context, custom Custom, js jetstream.JetStream) ([]*Runtime, error) {
	var out []*Runtime
	var sw *v1alpha1.Swarm
	if *o.swarm != "" {
		var err error
		if sw, err = v1alpha1.LoadSwarm(*o.swarm); err != nil {
			return nil, err
		}
	}
	for _, f := range append([]string{*o.file}, o.candidates...) {
		a, err := v1alpha1.LoadAgent(f)
		if err != nil {
			return nil, err
		}
		tokens := &AuthTokens{URL: *o.authURL, ServiceAccountTokenFile: *o.saToken}
		mcpTools, _, err := ConnectMCP(ctx, a, MCPOptions{ProxyURL: *o.toolsURL, Tokens: tokens})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		all := Custom{}
		for k, v := range custom {
			all[k] = v
		}
		for k, v := range mcpTools {
			all[k] = v
		}
		if sw != nil {
			board, err := SwarmTools(sw, a.Metadata.Name, nil)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			for k, v := range board {
				all[k] = v
			}
		}
		tools, err := BuildTools(a, all)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		rt := &Runtime{
			Agent: a, Tools: tools, JS: js, Project: *o.project, Env: *o.env,
			Source:  fmt.Sprintf("//flyerbase/projects/%s/envs/%s/agents/%s", *o.project, *o.env, a.Metadata.Name),
			DataURL: *o.dataURL, StorageURL: *o.storageURL,
			Model:  Gateway{URL: *o.gatewayURL},
			Tokens: tokens, Approvals: *o.approvals,
			Swarm: sw,
		}
		if err := rt.Ensure(ctx, *o.replicas); err != nil {
			return nil, err
		}
		out = append(out, rt)
	}
	return out, nil
}

func connect(url string) (*nats.Conn, jetstream.JetStream, error) {
	nc, err := natsconn.Connect(url, nats.MaxReconnects(-1))
	if err != nil {
		return nil, nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return nc, js, nil
}

func serve(custom Custom, args []string) error {
	o := newOptions("agent")
	addr := o.fs.String("addr", ":8080", "listen address")
	shadow := o.fs.Bool("shadow", false, "run every session in shadow: no writes, steps recorded as agent.v1.shadowStep")
	bucket := o.fs.String("rollouts-bucket", "", "follow the agent's release pointer in this KV bucket (FB_{PROJECT}_{ENV}_ROLLOUTS)")
	_ = o.fs.Parse(args)

	told, stop := drain.Signals()
	defer stop()
	// What the sessions need goes on until the last of them has ended.
	const grace = 30 * time.Second
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	nc, js, err := connect(*o.natsURL)
	if err != nil {
		return err
	}
	defer nc.Close()
	rts, err := o.runtimes(ctx, custom, js)
	if err != nil {
		return err
	}
	a := rts[0].Agent
	shutdown, err := telemetry.Setup(ctx, "flyerbase-agent-"+a.Metadata.Name)
	if err != nil {
		return err
	}
	defer func() { _ = shutdown(context.Background()) }()

	var h http.Handler
	switch {
	case *shadow:
		if len(rts) > 1 || *bucket != "" {
			return errors.New("-shadow runs one revision; use -candidate with a release pointer to mirror")
		}
		rts[0].Shadow = true
		h = rts[0].Handler()
	default:
		router, err := NewRouter(rts...)
		if err != nil {
			return err
		}
		if *bucket != "" {
			if err := follow(ctx, js, *bucket, router); err != nil {
				return err
			}
		}
		h = router.Handler()
	}
	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	revs := make([]string, 0, len(rts))
	for _, rt := range rts {
		revs = append(revs, rt.revision())
	}
	slog.InfoContext(ctx, "agent listening", "agent", a.Metadata.Name, "revisions", strings.Join(revs, ","),
		"triggers", strings.Join(triggerTypes(a), ","))
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}

// follow applies the agent's current release pointer, then every change.
func follow(ctx context.Context, js jetstream.JetStream, bucket string, router *Router) error {
	kv, err := js.KeyValue(ctx, bucket)
	if err != nil {
		return fmt.Errorf("rollouts bucket: %w", err)
	}
	p, err := rollout.ReadPointer(ctx, kv, rollout.KindAgent, router.Name())
	if err != nil {
		return err
	}
	if p != nil {
		if err := router.Route(ctx, p.Spec(), p.Traffic()); err != nil {
			// Serve the live revision rather than nothing; the pointer
			// applies once a replica with both revisions takes over.
			slog.ErrorContext(ctx, "apply release pointer", "err", err)
		}
	}
	go func() {
		if err := rollout.WatchPointers(ctx, kv, rollout.KindAgent, router); err != nil {
			slog.ErrorContext(ctx, "release pointer watch", "err", err)
		}
	}()
	return nil
}

func replayMain(custom Custom, args []string) error {
	o := newOptions("replay")
	stream := o.fs.String("stream", "", "stream holding the trigger events, e.g. FB_DEMO_DEV_STORAGE")
	since := o.fs.Duration("since", 24*time.Hour, "replay triggers from this long ago")
	limit := o.fs.Int("limit", 50, "most triggers to replay")
	asJSON := o.fs.Bool("json", false, "print the report as JSON instead of Markdown")
	_ = o.fs.Parse(args)
	if *stream == "" || len(o.candidates) != 1 {
		return errors.New("replay needs -stream and exactly one -candidate")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	nc, js, err := connect(*o.natsURL)
	if err != nil {
		return err
	}
	defer nc.Close()
	rts, err := o.runtimes(ctx, custom, js)
	if err != nil {
		return err
	}
	triggers, err := Triggers(ctx, js, *stream, time.Now().Add(-*since), *limit, rts[0].Agent, rts[1].Agent)
	if err != nil {
		return err
	}
	rep, err := Replay(ctx, rts[0], rts[1], triggers)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Print(rep.Markdown())
	return nil
}

// Triggers reads up to limit events from a stream, starting at since, that
// any of the agents would be triggered by. Each keeps its stream sequence,
// which event delegation needs.
func Triggers(ctx context.Context, js jetstream.JetStream, stream string, since time.Time, limit int, agents ...*v1alpha1.Agent) ([]*event.Event, error) {
	cons, err := js.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &since,
	})
	if err != nil {
		return nil, err
	}
	var out []*event.Event
	for len(out) < limit {
		batch, err := cons.FetchNoWait(500)
		if err != nil {
			return nil, err
		}
		n := 0
		for m := range batch.Messages() {
			n++
			var e event.Event
			if json.Unmarshal(m.Data(), &e) != nil {
				continue
			}
			for _, a := range agents {
				if a.Matches(e.Type, e.Subject) {
					if md, err := m.Metadata(); err == nil && e.Sequence == "" {
						e.Sequence = strconv.FormatUint(md.Sequence.Stream, 10)
					}
					out = append(out, &e)
					break
				}
			}
			if len(out) == limit {
				break
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	return out, nil
}

func triggerTypes(a *v1alpha1.Agent) []string {
	var out []string
	for _, t := range a.Spec.Triggers {
		out = append(out, t.Type)
	}
	return out
}
