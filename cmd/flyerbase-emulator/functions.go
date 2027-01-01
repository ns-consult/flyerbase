package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	flagsets "github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/jobs"
	"github.com/ns-consult/flyerbase/internal/localfn"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/topics"
)

// functionStart is how long a function's program may take until it answers.
var functionStart = 2 * time.Minute

// localFunctions are the functions beside the emulator: programs that it starts,
// or that run already, and the dispatcher that brings them their events.
type localFunctions struct {
	project, env string
	list         []*localFunction
	out          io.Writer // what the programs print

	tokens  string // with -auth, a directory for the functions' own tokens
	d       *dispatch.Dispatcher
	started chan struct{} // closed when start is over
	failed  error         // what start said; read it after started
}

type localFunction struct {
	fn      *v1alpha1.Function
	url     string // where it answers
	command string // empty for one that runs already

	cmd  *exec.Cmd
	done chan struct{} // closed when the program has ended
}

// functionFlag is -function: NAME=URL or NAME=COMMAND, by name.
type functionFlag map[string]string

func (f functionFlag) String() string { return "" }

func (f functionFlag) Set(s string) error {
	name, at, ok := strings.Cut(s, "=")
	if !ok || name == "" || strings.TrimSpace(at) == "" {
		return errors.New("want NAME=COMMAND or NAME=URL, such as 'thumbnails=npm start' or thumbnails=http://127.0.0.1:9000")
	}
	if _, twice := f[name]; twice {
		return fmt.Errorf("function %q is there twice", name)
	}
	if strings.HasPrefix(at, "http://") || strings.HasPrefix(at, "https://") {
		if err := localfn.CheckURL(at); err != nil {
			return err
		}
	}
	f[name] = at
	return nil
}

// readFunctions reads the Function files in paths, and says where each of the
// functions in at is. The ones that at doesn't name aren't started.
func readFunctions(project, env, paths string, at functionFlag) (*localFunctions, error) {
	if paths == "" {
		if len(at) > 0 {
			return nil, errors.New("-function needs -functions, the files that say what wakes each function")
		}
		return nil, nil
	}
	files, err := localfn.Files(strings.Split(paths, ","))
	if err != nil {
		return nil, fmt.Errorf("-functions: %w", err)
	}
	l := &localFunctions{project: project, env: env, out: os.Stderr}
	seen := map[string]bool{}
	for _, file := range files {
		fns, err := localfn.Read(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for _, fn := range fns {
			if seen[fn.Name] {
				return nil, fmt.Errorf("%s: function %q is in another file too", file, fn.Name)
			}
			seen[fn.Name] = true
			if _, err := localfn.Trigger(project, env, fn, ""); err != nil {
				return nil, fmt.Errorf("%s: function %q: %w", file, fn.Name, err)
			}
			where, ok := at[fn.Name]
			if !ok {
				slog.Info("no -function for it: left out", "function", fn.Name)
				continue
			}
			f := &localFunction{fn: fn}
			if strings.HasPrefix(where, "http://") || strings.HasPrefix(where, "https://") {
				f.url = where
			} else {
				f.command = where
			}
			l.list = append(l.list, f)
		}
	}
	for name := range at {
		if !seen[name] {
			return nil, fmt.Errorf("-function %s: none of the files has a function with this name", name)
		}
	}
	return l, nil
}

// serveTopics lets apps publish to topics, which nothing but a function hears.
// Who may is decided as for queues.
func (l *localFunctions) serveTopics(ctx context.Context, mux *http.ServeMux, js jetstream.JetStream, like tasks.API) error {
	if l == nil {
		return nil
	}
	env := topics.Env{JS: js, Project: l.project, Env: l.env, Replicas: 1}
	if err := env.Ensure(ctx); err != nil {
		return fmt.Errorf("topics stream: %w", err)
	}
	(&topics.API{Env: env, Rules: like.Rules, Verifier: like.Verifier, Live: like.Live,
		Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/topics", l.project, l.env)}).Register(mux)
	return nil
}

// begin starts the functions beside the server, since one of them may ask for
// documents before it listens. If one doesn't start, stop ends the emulator.
func (l *localFunctions) begin(ctx context.Context, stop func(), js jetstream.JetStream, shards int, data string, signIn *authService) {
	if l == nil {
		return
	}
	l.started = make(chan struct{})
	go func() {
		defer close(l.started)
		if l.failed = l.start(ctx, js, shards, data, signIn); l.failed != nil {
			stop()
			return
		}
		fmt.Println("ready: every function answers")
	}()
}

// end stops what begin started, and says why it didn't start.
func (l *localFunctions) end() error {
	if l == nil {
		return nil
	}
	<-l.started
	l.stop()
	if errors.Is(l.failed, context.Canceled) {
		return nil
	}
	return l.failed
}

// start runs each program, waits until all of them answer, and then lets the
// dispatcher deliver. What was written before that isn't delivered, unless the
// emulator's data was kept: then each goes on where it stood.
func (l *localFunctions) start(ctx context.Context, js jetstream.JetStream, shards int, data string, signIn *authService) error {
	if signIn != nil {
		dir, err := os.MkdirTemp("", "flyerbase-emulator-functions-")
		if err != nil {
			return err
		}
		l.tokens = dir
	}
	for _, f := range l.list {
		if t := f.fn.Spec.Trigger; signIn == nil && t != nil && t.User != nil {
			return fmt.Errorf("function %s has a trigger on users, and there are none without -auth", f.fn.Name)
		}
		if f.command == "" {
			continue
		}
		if err := f.run(l, data, signIn); err != nil {
			return fmt.Errorf("function %s: %w", f.fn.Name, err)
		}
	}
	for _, f := range l.list {
		if f.command != "" {
			if err := f.answers(ctx); err != nil {
				return fmt.Errorf("function %s: %w", f.fn.Name, err)
			}
			go f.watch(ctx)
		}
	}
	var file []dispatch.FileTrigger
	for _, f := range l.list {
		tr, err := localfn.Trigger(l.project, l.env, f.fn, f.url)
		if err != nil {
			return err
		}
		if tr != nil {
			file = append(file, *tr)
		}
	}
	return l.deliver(ctx, js, shards, file)
}

// deliver is what flyerbase-dispatcher does on a cluster.
func (l *localFunctions) deliver(ctx context.Context, js jetstream.JetStream, shards int, file []dispatch.FileTrigger) error {
	raw, err := json.Marshal(map[string]any{"triggers": file})
	if err != nil {
		return err
	}
	ts, err := dispatch.ParseConfig(raw)
	if err != nil {
		return err
	}
	stream, prefix := dispatch.DeadLetterNames(l.project, l.env)
	if _, err := js.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig(stream, prefix, 1)); err != nil {
		return fmt.Errorf("dead letter stream: %w", err)
	}
	schedules := schedule.Env{JS: js, Project: l.project, Env: l.env, Replicas: 1}
	queues := tasks.Env{JS: js, Project: l.project, Env: l.env, Replicas: 1}
	if err := errors.Join(schedules.Ensure(ctx), queues.Ensure(ctx),
		jobs.Env{JS: js, Project: l.project, Env: l.env, Replicas: 1}.Ensure(ctx), flagsets.Env{JS: js, Project: l.project, Env: l.env, Replicas: 1}.Ensure(ctx)); err != nil {
		return err
	}
	ts, specs := dispatch.WithSchedules(schedules, ts)
	if ts, err = dispatch.WithQueues(queues, ts); err != nil {
		return err
	}
	if ts, err = dispatch.WithShards(l.project, l.env, shards, ts); err != nil {
		return err
	}
	if err := schedules.Apply(ctx, specs); err != nil {
		return fmt.Errorf("schedules: %w", err)
	}
	l.d = &dispatch.Dispatcher{JS: js, DeadLetterStream: stream, DeadLetterPrefix: prefix, Tasks: queues}
	return l.d.Apply(ctx, ts)
}

// stop ends deliveries first, then the programs with all that they started.
func (l *localFunctions) stop() {
	if l.d != nil {
		l.d.Stop()
	}
	var wg sync.WaitGroup
	for _, f := range l.list {
		if f.cmd == nil {
			continue
		}
		wg.Go(func() {
			askToEnd(f.cmd)
			select {
			case <-f.done:
			case <-time.After(5 * time.Second):
			}
			end(f.cmd) // also what outlived its parent
			<-f.done
		})
	}
	wg.Wait()
	if l.tokens != "" {
		_ = os.RemoveAll(l.tokens)
	}
}

// run starts the function's program on a free port.
func (f *localFunction) run(l *localFunctions, data string, signIn *authService) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	f.url = "http://127.0.0.1:" + strconv.Itoa(port)
	env, err := f.environ(l, port, data, signIn)
	if err != nil {
		return err
	}
	f.cmd = shell(f.command)
	f.cmd.Env = env
	out := &lines{to: l.out, name: f.fn.Name}
	f.cmd.Stdout, f.cmd.Stderr = out, out
	f.cmd.WaitDelay = time.Second
	if err := f.cmd.Start(); err != nil {
		f.cmd = nil
		return err
	}
	f.done = make(chan struct{})
	go func() {
		_ = f.cmd.Wait()
		close(f.done)
	}()
	return nil
}

// environ is what a cluster would give the function, as far as there is any of
// it here, over what the emulator itself was started with.
func (f *localFunction) environ(l *localFunctions, port int, data string, signIn *authService) ([]string, error) {
	own := map[string]string{"FLYERBASE_DATA_URL": data, "FLYERBASE_STORAGE_URL": data}
	if signIn != nil {
		// As on a cluster: a token that says which workload it is, for the
		// Auth API to exchange, also for one that acts for a user.
		token, err := signIn.workloadToken(f.fn.Name)
		if err != nil {
			return nil, err
		}
		file := filepath.Join(l.tokens, f.fn.Name)
		if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
			return nil, err
		}
		own["FLYERBASE_AUTH_URL"], own["FLYERBASE_SA_TOKEN_FILE"], own["FLYERBASE_TOKEN"] = signIn.url, file, ""
	} else {
		// The emulator's services take claims without a signature.
		claims, err := json.Marshal(map[string]any{"sub": f.fn.Name, "kind": "workload"})
		if err != nil {
			return nil, err
		}
		own["FLYERBASE_TOKEN"] = base64.RawURLEncoding.EncodeToString(claims)
	}
	for _, e := range f.fn.Spec.Env {
		if _, ours := own[e.Name]; ours {
			continue // the file has the cluster's
		}
		if e.ValueFrom != nil {
			if _, set := os.LookupEnv(e.Name); !set {
				slog.Warn("a secret or a ConfigMap has this setting on a cluster: export it before you start the emulator", "function", f.fn.Name, "name", e.Name)
			}
			continue
		}
		own[e.Name] = e.Value
	}
	own["PORT"] = strconv.Itoa(port)
	own["FLYERBASE_PROJECT"], own["FLYERBASE_ENV"], own["FLYERBASE_FUNCTION"] = l.project, l.env, f.fn.Name
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(slices.Collect(maps.Keys(own)), k) {
			env = append(env, kv)
		}
	}
	for k, v := range own {
		if v != "" || k != "FLYERBASE_TOKEN" {
			env = append(env, k+"="+v)
		}
	}
	return env, nil
}

// answers waits until the program takes connections.
func (f *localFunction) answers(ctx context.Context) error {
	deadline := time.Now().Add(functionStart)
	for {
		c, err := net.DialTimeout("tcp", strings.TrimPrefix(f.url, "http://"), time.Second)
		if err == nil {
			return c.Close()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.done:
			return fmt.Errorf("its program ended (%s) before it listened at the port in $PORT", f.cmd.ProcessState)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its program doesn't listen at 127.0.0.1 and the port in $PORT after %s", functionStart)
		}
	}
}

// watch says so if the program ends by itself. Its events are tried again as
// often as its file says, and then listed by flyerbase functions failed.
func (f *localFunction) watch(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-f.done:
		if ctx.Err() == nil {
			slog.Error("the function's program has ended", "function", f.fn.Name, "state", f.cmd.ProcessState.String())
		}
	}
}

// lines writes what a program prints line by line, with its name before each.
type lines struct {
	to   io.Writer
	name string
	mu   sync.Mutex
	rest []byte
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rest = append(l.rest, p...)
	for {
		i := slices.Index(l.rest, '\n')
		if i < 0 {
			return len(p), nil
		}
		if _, err := fmt.Fprintf(l.to, "[%s] %s\n", l.name, l.rest[:i]); err != nil {
			return 0, err
		}
		l.rest = l.rest[i+1:]
	}
}
