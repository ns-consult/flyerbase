// Command flyerbase-lock-assistant is the lock assistant for shared
// problems (issue #344; docs/problems.md, "The platform's lock assistant"):
// the house agent that attacks each spec on the desk before a person locks
// it. It has a model write fakes, hand-ins that game the spec's tests, tries
// them on the head of the repository's branch, and records them on the
// desk. The checker runs them again for the lock card.
//
// A model's tokens cost money, so -tasks has to say which tasks it may
// spend them on, or "all", and -spec-tokens is the most each spec may cost.
// The model gateway's budget for the assistant is the most they all may.
//
// The model writes text and runs nothing. The fakes run where hand-ins do:
// with -runner sandbox, in sandbox pods with no network and no credentials.
// -runner local runs them in this process, next to the assistant's
// credentials: it is for local development only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/checker/checkflags"
	"github.com/ns-consult/flyerbase/internal/lockassist"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

const name = "flyerbase-lock-assistant"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		slog.Error(name, "err", err)
		os.Exit(1)
	}
}

type config struct {
	addr, deskURL, gatewayURL, authURL, saToken string
	problems, tasks                             []string // no tasks means every task
	checks                                      checkflags.Flags
	model, session                              string
	rounds, specTokens, answerTokens            int
	codeBytes, parallel                         int
	poll                                        time.Duration
	once                                        bool
}

func parse(args []string) (config, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	var c config
	var problems, tasks string
	fs.StringVar(&c.addr, "addr", ":8080", "listen address for /healthz and /metrics")
	fs.StringVar(&c.deskURL, "desk", "http://flyerbase-desk:8080/mcp", "the desk's MCP endpoint")
	fs.StringVar(&c.gatewayURL, "modelgw", "http://flyerbase-modelgw:8080", "model gateway base URL")
	fs.StringVar(&c.authURL, "auth", "", "Auth API base URL, where the assistant exchanges its service account token for its agent token, which needs the scopes problems:read and problems:review")
	fs.StringVar(&c.saToken, "sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience flyerbase-auth)")
	fs.StringVar(&problems, "problems", "", "comma-separated ids of the problems whose specs to attack")
	fs.StringVar(&tasks, "tasks", "", `comma-separated ids of the only tasks to spend tokens on, or "all"`)
	c.checks.Add(fs)
	fs.StringVar(&c.model, "model", "lock-assistant", "the Model the gateway answers with; its family has to be the one the assistant's revision at the Auth API names")
	fs.StringVar(&c.session, "session", lockassist.DefaultSession, "the session the gateway counts the assistant's tokens under")
	fs.IntVar(&c.rounds, "rounds", lockassist.DefaultRounds, "how many times to ask the model for fakes on a spec: again after the first time, with what the tests caught")
	fs.IntVar(&c.specTokens, "spec-tokens", lockassist.DefaultSpecTokens, "the most tokens a spec may cost, in and out")
	fs.IntVar(&c.answerTokens, "answer-tokens", lockassist.DefaultAnswerTokens, "the most tokens one answer may take, thinking included")
	fs.IntVar(&c.codeBytes, "code-bytes", lockassist.DefaultCodeBytes, "how much of the code a spec is about the model sees")
	fs.IntVar(&c.parallel, "parallel", 1, "how many fakes to try at a time")
	fs.DurationVar(&c.poll, "poll", time.Minute, "time between looks for specs to attack")
	fs.BoolVar(&c.once, "once", false, "attack the specs waiting now, print how many attacks were recorded, and exit")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	c.problems, c.tasks = checkflags.List(problems), checkflags.List(tasks)
	switch {
	case fs.NArg() > 0:
		return c, fmt.Errorf("unexpected arguments %q", fs.Args())
	case len(c.problems) == 0:
		return c, errors.New("set -problems, the problems whose specs to attack")
	case len(c.tasks) == 0:
		return c, errors.New(`set -tasks, the tasks to spend tokens on, or "all"`)
	case c.authURL == "":
		return c, errors.New("set -auth, the Auth API that gives the assistant its agent token")
	case !webAddress(c.deskURL):
		return c, fmt.Errorf("-desk %q: want the http or https address of the desk's MCP endpoint", c.deskURL)
	case c.model == "" || c.session == "":
		return c, errors.New("-model and -session can't be empty")
	case min(c.rounds, c.specTokens, c.answerTokens, c.codeBytes, c.parallel) <= 0 || c.poll <= 0:
		return c, fmt.Errorf("-rounds %d, -spec-tokens %d, -answer-tokens %d, -code-bytes %d, -parallel %d and -poll %s must be positive",
			c.rounds, c.specTokens, c.answerTokens, c.codeBytes, c.parallel, c.poll)
	}
	if len(c.tasks) == 1 && c.tasks[0] == "all" {
		c.tasks = nil
	}
	return c, c.checks.Check()
}

func webAddress(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// signedIn sends the assistant's agent token with each request to the
// desk.
type signedIn struct{ tokens agent.TokenSource }

func (t signedIn) RoundTrip(r *http.Request) (*http.Response, error) {
	creds, err := t.tokens.For(r.Context(), nil, false)
	if err != nil {
		return nil, fmt.Errorf("the assistant's token: %w", err)
	}
	r = r.Clone(r.Context())
	creds.Apply(r)
	return http.DefaultTransport.RoundTrip(r)
}

// assistant attacks specs on the desk, and tries its fakes with r. It signs
// in with its own agent token, which goes to the desk and the gateway alone.
func assistant(c config, r checker.FakeRunner) *lockassist.Assistant {
	tokens := &agent.AuthTokens{URL: c.authURL, ServiceAccountTokenFile: c.saToken}
	repo := c.checks.Repo
	return &lockassist.Assistant{
		Desk: lockassist.MCPDesk{Server: &mcpclient.Server{Endpoint: c.deskURL, Client: name, HTTP: &http.Client{
			Transport:     signedIn{tokens},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}},
		Model:        lockassist.GatewayModel{Gateway: agent.Gateway{URL: c.gatewayURL}, Tokens: tokens},
		Runner:       r,
		Repo:         &repo,
		Problems:     c.problems,
		Tasks:        c.tasks,
		ModelName:    c.model,
		Session:      c.session,
		Rounds:       c.rounds,
		SpecTokens:   c.specTokens,
		AnswerTokens: c.answerTokens,
		CodeBytes:    c.codeBytes,
		Parallel:     c.parallel,
	}
}

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return mux
}

func run(args []string, stdout io.Writer) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	r, err := c.checks.Runner()
	if err != nil {
		return err
	}
	a := assistant(c, r)
	if c.once {
		n, err := a.Once(ctx)
		word := "attacks"
		if n == 1 {
			word = "attack"
		}
		_, _ = fmt.Fprintf(stdout, "recorded %d %s\n", n, word)
		return err
	}
	shutdown, err := telemetry.Setup(ctx, name)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	srv := &http.Server{Addr: c.addr, Handler: handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx, c.poll) }()
	slog.Info("attacking specs", "addr", c.addr, "desk", c.deskURL, "problems", c.problems, "tasks", c.tasks, "model", c.model,
		"specTokens", c.specTokens, "repository", c.checks.Repo.URL, "branch", c.checks.Repo.Branch, "poll", c.poll)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	// The fakes it was trying hold sandbox pods, which it gives back.
	select {
	case <-done:
	case <-sctx.Done():
	}
	return err
}
