// Command flyerbase-rules is the rules engine service: the one place in
// Flyerbase that makes access decisions. See docs/rules.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/bundle"
	"github.com/ns-consult/flyerbase/internal/share"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	if len(os.Args) > 1 && os.Args[1] == "diff" {
		if err := diff(os.Args[2:]); err != nil {
			slog.Error("flyerbase-rules diff", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "fetch" {
		if err := fetch(os.Args[2:]); err != nil {
			slog.Error("flyerbase-rules fetch", "err", err)
			os.Exit(1)
		}
		return
	}
	telemetry.Logs("flyerbase-rules")
	if err := run(); err != nil {
		slog.Error("flyerbase-rules", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8181", "listen address")
	dir := flag.String("rules", "/etc/flyerbase/rules", "ruleset directory (one .cedarschema plus .cedar files)")
	poll := flag.Duration("poll", 5*time.Second, "how often to check the ruleset for changes; 0 disables")
	natsURL := flag.String("nats", "", "NATS URL for the decision log; empty disables it")
	subj := flag.String("decision-subject", "fb.system.dev.decisions", "decision log subject")
	source := flag.String("source", "//flyerbase/rules", "CloudEvents source for decision events")
	candDir := flag.String("candidate-rules", "", "candidate ruleset directory to shadow or canary; empty disables")
	candWeight := flag.Int("candidate-weight", -1, "percent of subjects the candidate enforces for, without a rollout (0 = shadow only; -1 = wait for a release pointer)")
	bucket := flag.String("rollouts-bucket", "", "KV bucket of release pointers (FB_{PROJECT}_{ENV}_ROLLOUTS); empty disables")
	name := flag.String("ruleset-name", "default", "this ruleset's rollout target name")
	flag.String("pg", "", "not used any more: related documents come from the commit log")
	entities := flag.String("entities", "", "entity type=collection pairs, e.g. Event=events,Approval=approvals: the documents that rules can read (resource.event.owner), from the commit log of -project, -env and -database at -nats; empty: rules that need one fail closed")
	imported := flag.Bool("imported", false, "the ruleset was made by `flyerbase rules import`: take what -entities would say from its paths.json, now and at each reload, and don't start without that file (docs/rules-firestore.md)")
	project := flag.String("project", "", "project whose documents rules read; required with -entities and -imported")
	env := flag.String("env", "", "environment whose documents rules read; required with -entities and -imported")
	db := flag.String("database", "default", "database whose documents rules read")
	shards := flag.Int("shards", 1, "commit log shards of the database (ADR-0013), as for flyerbase-data")
	sharesFile := flag.String("shares", "", "JSON file of the collections this environment shares with other project environments (ADR-0019): adds the SharedPrincipal type and one permit per share to the ruleset, reloaded with it")
	liveBundle := flag.String("rules-bundle", "", "signed OCI ruleset bundle (registry/repo@sha256:...) to pull and serve instead of -rules")
	candBundle := flag.String("candidate-bundle", "", "signed OCI ruleset bundle to pull as the candidate, instead of -candidate-rules")
	bundleIdentity := flag.String("bundle-identity", "", "regular expression a bundle's keyless signing identity must match; required with a bundle")
	bundleIssuer := flag.String("bundle-issuer", bundle.GitHubIssuer, "OIDC issuer of a bundle's signing certificate")
	bundleDir := flag.String("bundle-dir", "/var/lib/flyerbase/bundles", "writable directory bundles and the Sigstore TUF cache go in")
	storageDir := flag.String("storage-rules", "", "directory that `flyerbase rules import` made of a storage.rules file, served beside -rules: the Storage API's requests go to it, all others to -rules; needs -nats, -project and -env, whose documents its rules look up (docs/rules-storage.md)")
	flag.Parse()
	if *imported && *entities != "" {
		return errors.New("-imported replaces -entities: set only one of them")
	}
	if *storageDir != "" {
		if err := checkStorageFlags(*dir, *storageDir, *candDir, *liveBundle, *candBundle); err != nil {
			return err
		}
	}
	if *liveBundle != "" || *candBundle != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		live, cand, err := fetchBundles(ctx, *liveBundle, *candBundle, *bundleDir, bundle.Policy{Identity: *bundleIdentity, Issuer: *bundleIssuer})
		cancel()
		if err != nil {
			return err
		}
		if live != "" {
			*dir = live
		}
		if cand != "" {
			*candDir = cand
		}
	}

	rs, err := rules.LoadDir(*dir, sharesOption(*sharesFile))
	if err != nil {
		return fmt.Errorf("load ruleset: %w", err)
	}
	eng := rules.New(rs)
	slog.Info("ruleset loaded", "revision", rs.Revision, "dir", *dir)
	var files *rules.Engine
	if *storageDir != "" {
		if forFiles(rs.Manifest) {
			return fmt.Errorf("-rules %s has rules for files: with -storage-rules, -rules is for documents", *dir)
		}
		frs, err := loadStorage(*storageDir, nil)
		if err != nil {
			return fmt.Errorf("-storage-rules: %w", err)
		}
		files = rules.New(frs)
		slog.Info("ruleset for files loaded", "revision", frs.Revision, "dir", *storageDir)
	}

	var js jetstream.JetStream
	if *natsURL != "" {
		nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		pub, err := newAsyncPublisher(nc, ackTimeout)
		if err != nil {
			nc.Close()
			return fmt.Errorf("jetstream: %w", err)
		}
		defer func() { _ = nc.Drain() }()
		js = pub.js
		eng.Sink = rules.LogSink{Pub: pub, Subject: *subj, Source: *source}
		if files != nil {
			files.Sink = eng.Sink
		}
	}

	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	var lookups *ruledata.Imported
	if *imported {
		if js == nil || *project == "" || *env == "" {
			return errors.New("-imported needs -nats, -project and -env: the commit log that get() and exists() read documents from")
		}
		l, err := loader(js, subject.Scope{Project: *project, Env: *env, Database: *db}, *shards, "")
		if err != nil {
			return err
		}
		lookups = &ruledata.Imported{From: l}
		if err := lookups.Add(*dir); err != nil {
			return fmt.Errorf("-imported: %w", err)
		}
		eng.Loader = lookups
	}
	if *entities != "" {
		if js == nil || *project == "" || *env == "" {
			return errors.New("-entities needs -nats, -project and -env: the commit log that rules read documents from")
		}
		l, err := loader(js, subject.Scope{Project: *project, Env: *env, Database: *db}, *shards, *entities)
		if err != nil {
			return err
		}
		eng.Loader = l
		slog.InfoContext(ctx, "reading related documents from the commit log", "entities", *entities)
	}
	// The rules for files read documents as they would with a service of their own,
	// started with -imported: with a loader that knows only what their paths.json says.
	var fileLookups *ruledata.Imported
	if files != nil {
		if js == nil || *project == "" || *env == "" {
			return errors.New("-storage-rules needs -nats, -project and -env: the commit log that firestore.get() and firestore.exists() read documents from")
		}
		l, err := loader(js, subject.Scope{Project: *project, Env: *env, Database: *db}, *shards, "")
		if err != nil {
			return err
		}
		fileLookups = &ruledata.Imported{From: l}
		if err := fileLookups.Add(*storageDir); err != nil {
			return fmt.Errorf("-storage-rules: %w", err)
		}
		files.Loader = fileLookups
	}
	shutdown, err := telemetry.Setup(ctx, "flyerbase-rules")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	lib := &library{sets: map[string]*rules.RuleSet{rs.Revision: rs}}
	w := &watcher{eng: eng, lib: lib, dir: *dir, candDir: *candDir, shares: *sharesFile, live: rs.Revision, lookups: lookups}
	var svc rules.Service = eng
	if files != nil {
		w.files, w.filesDir, w.filesLive, w.filesLookups = files, *storageDir, files.Revision(), fileLookups
		svc = &rules.Both{Documents: eng, Files: files}
	}
	w.reload()
	if *candWeight >= 0 && w.cand != nil && w.cand.Revision != rs.Revision {
		eng.Stage("flag", w.cand, rollout.Traffic{Stable: rs.Revision, Weight: *candWeight, Mirror: true})
		slog.InfoContext(ctx, "candidate ruleset staged", "revision", w.cand.Revision, "weight", *candWeight)
	}
	if *bucket != "" {
		if js == nil {
			return errors.New("-rollouts-bucket needs -nats")
		}
		kv, err := js.KeyValue(ctx, *bucket)
		if err != nil {
			return fmt.Errorf("rollouts bucket: %w", err)
		}
		w.pointer = func() {
			p, err := rollout.ReadPointer(ctx, kv, rollout.KindRuleSet, *name)
			if err != nil || p == nil {
				return
			}
			if err := w.router().Route(ctx, p.Spec(), p.Traffic()); err != nil {
				slog.WarnContext(ctx, "apply release pointer", "err", err)
			}
		}
		go func() {
			if err := rollout.WatchPointers(ctx, kv, rollout.KindRuleSet, rollout.RouterFunc(
				func(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
					if spec.Target != *name {
						return nil
					}
					slog.InfoContext(ctx, "release pointer", "rollout", spec.ID, "candidate", spec.Candidate, "weight", t.Weight, "mirror", t.Mirror)
					return w.router().Route(ctx, spec, t)
				})); err != nil {
				slog.ErrorContext(ctx, "release pointer watch", "err", err)
			}
		}()
	}
	go w.run(ctx, *poll)

	srv := &http.Server{Addr: *addr, Handler: telemetry.WithMetrics(rules.Handler(svc)), ReadHeaderTimeout: 5 * time.Second}
	slog.InfoContext(ctx, "listening", "addr", *addr)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}

// loader reads the documents of entities, type=collection pairs, from the
// commit log of scope.
func loader(js jetstream.JetStream, scope subject.Scope, shards int, entities string) (ruledata.Loader, error) {
	l := ruledata.Loader{Log: &commitlog.Log{JS: js, Scope: scope}, Collections: map[string]string{}}
	for _, kv := range strings.Split(entities, ",") {
		if typ, coll, ok := strings.Cut(strings.TrimSpace(kv), "="); ok {
			l.Collections[typ] = coll
		}
	}
	if shards != 1 {
		var err error
		if l.Shards, err = commitlog.NewSharded(js, scope, shards, 0, 0); err != nil {
			return l, fmt.Errorf("-shards: %w", err)
		}
	}
	return l, nil
}

// newVerifier is swapped in tests, which trust a virtual Sigstore.
var newVerifier = bundle.NewVerifierCache

// fetchBundles verifies and pulls the live and candidate bundles into
// dir/live and dir/candidate, returning the directories to load. A bundle
// that is unsigned, signed by anyone else, or doesn't match its revision
// fails the start, so the engine never serves an unverified ruleset.
func fetchBundles(ctx context.Context, live, cand, dir string, p bundle.Policy) (liveDir, candDir string, err error) {
	if p.Identity == "" {
		return "", "", errors.New("-rules-bundle and -candidate-bundle need -bundle-identity")
	}
	v, err := newVerifier(p, filepath.Join(dir, "tuf"))
	if err != nil {
		return "", "", err
	}
	get := func(ref, name string) (string, error) {
		if ref == "" {
			return "", nil
		}
		out := filepath.Join(dir, name)
		if err := os.RemoveAll(out); err != nil {
			return "", err
		}
		rev, err := bundle.Fetch(ctx, ref, out, v)
		if err != nil {
			return "", fmt.Errorf("%s bundle %s: %w", name, ref, err)
		}
		slog.InfoContext(ctx, "ruleset bundle verified", "which", name, "ref", ref, "revision", rev, "identity", p.Identity)
		return out, nil
	}
	if liveDir, err = get(live, "live"); err != nil {
		return "", "", err
	}
	if candDir, err = get(cand, "candidate"); err != nil {
		return "", "", err
	}
	return liveDir, candDir, nil
}

// library holds every ruleset this process has loaded, by revision, so a
// release pointer can name any of them.
type library struct {
	mu   sync.Mutex
	sets map[string]*rules.RuleSet
}

func (l *library) add(rs *rules.RuleSet) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets[rs.Revision] = rs
}

func (l *library) lookup(_ context.Context, rev string) (*rules.RuleSet, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rs, ok := l.sets[rev]; ok {
		return rs, nil
	}
	for _, rs := range l.sets {
		if rs.Is(rev) {
			return rs, nil
		}
	}
	return nil, fmt.Errorf("ruleset %s is not loaded here; mount it as -rules or -candidate-rules", rev)
}

// watcher reloads the ruleset directories when their files change, and on
// SIGHUP. A ruleset that fails validation is reported and the live one keeps
// serving. A changed live directory is released at once only when no
// release pointer is in use; otherwise the rollout decides.
type watcher struct {
	eng     *rules.Engine
	lib     *library
	dir     string
	candDir string
	shares  string // -shares file, read again on every reload
	live    string // revision last loaded from dir
	cand    *rules.RuleSet
	lookups *ruledata.Imported // with -imported
	pointer func()             // re-applies the release pointer, if there is one

	// With -storage-rules: the engine of the rules for files, their directory,
	// the revision last loaded from it, and what reads their documents.
	files        *rules.Engine
	filesDir     string
	filesLive    string
	filesLookups *ruledata.Imported
}

func (w *watcher) router() rules.Router { return rules.Router{Engine: w.eng, Lookup: w.lib.lookup} }

// load reads a ruleset directory. The documents that an imported ruleset
// looks up are known before the engine can enforce it.
func (w *watcher) load(dir string) (*rules.RuleSet, error) {
	if w.lookups != nil {
		if err := w.lookups.Add(dir); err != nil {
			return nil, err
		}
	}
	return rules.LoadDir(dir, sharesOption(w.shares))
}

func (w *watcher) reload() {
	changed := false
	if rs, err := settle(func() (*rules.RuleSet, error) { return w.load(w.dir) }, w.live); err != nil {
		if w.files != nil {
			slog.Warn("ruleset for documents rejected, keeping the live one", "flag", "-rules", "dir", w.dir, "err", err)
		} else {
			slog.Warn("ruleset rejected, keeping the live one", "err", err)
		}
	} else if w.files != nil && forFiles(rs.Manifest) {
		slog.Warn("ruleset for documents rejected, keeping the live one", "flag", "-rules", "dir", w.dir, "err", "it has rules for files, which go in -storage-rules")
	} else if rs.Revision != w.live {
		w.lib.add(rs)
		w.live = rs.Revision
		changed = true
		if w.pointer == nil {
			old := w.eng.Use(rs)
			slog.Info("ruleset released", "from", old.Revision, "to", rs.Revision)
		}
	}
	if w.candDir != "" {
		if rs, err := w.load(w.candDir); err != nil {
			slog.Warn("candidate ruleset rejected", "err", err)
		} else if w.cand == nil || rs.Revision != w.cand.Revision {
			w.lib.add(rs)
			w.cand = rs
			changed = true
			slog.Info("candidate ruleset loaded", "revision", rs.Revision)
		}
	}
	if w.files != nil {
		w.reloadFiles()
	}
	// A newly loaded ruleset may be the one a pointer was waiting for.
	if changed && w.pointer != nil {
		w.pointer()
	}
}

// settlePause is how long settle waits before it loads a changed directory again.
const settlePause = 10 * time.Millisecond

// settle is load, and once more a moment later when it gives another revision
// than live, until two loads agree. While a directory is written over, it can
// hold the new policies beside the old paths.json, and that ruleset is never
// released.
func settle(load func() (*rules.RuleSet, error), live string) (*rules.RuleSet, error) {
	rs, err := load()
	for range 3 {
		if err != nil || rs.Revision == live {
			return rs, err
		}
		time.Sleep(settlePause)
		again, againErr := load()
		if againErr == nil && again.Revision == rs.Revision {
			return again, nil
		}
		rs, err = again, againErr
	}
	return rs, err
}

func (w *watcher) run(ctx context.Context, every time.Duration) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var tick <-chan time.Time
	if every > 0 {
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
		case <-tick:
		}
		w.reload()
	}
}

// sharesOption reads the shares file for a ruleset load. A file that fails
// to parse fails the load, so the live ruleset keeps serving with the
// shares it was loaded with. A missing file shares nothing, as in the Data
// API, so deleting it revokes every share.
func sharesOption(path string) rules.LoadOption {
	if path == "" {
		return func(*rules.LoadOptions) {}
	}
	return func(o *rules.LoadOptions) {
		set, err := share.Load(path)
		if errors.Is(err, os.ErrNotExist) {
			set, err = &share.Set{}, nil
		}
		if err != nil {
			o.Err = fmt.Errorf("shares: %w", err)
			return
		}
		rules.WithShares(set)(o)
	}
}
