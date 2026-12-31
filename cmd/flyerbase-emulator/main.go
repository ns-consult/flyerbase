// Command flyerbase-emulator runs a database for local development and SDK
// tests in one process: an embedded NATS JetStream server, the projection
// materializer, the rules engine, the Data API, the realtime gateway and the
// Storage API, all on one port with CORS open. It runs a Postgres of its own for the
// projection unless -pg names one.
//
// Like Firebase's emulators, it does not verify token signatures: a bearer
// token is a JWT whose payload is trusted as is, or a bare base64url claims
// payload such as {"sub":"alice"}. Never expose it to a network.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/firestoreapi"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/openapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-emulator", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:8090", "listen address (keep it on loopback)")
	pgURL := flag.String("pg", os.Getenv("FLYERBASE_EMULATOR_PG"), "Postgres URL for the projection (or FLYERBASE_EMULATOR_PG); empty runs a Postgres of its own, downloaded on first use")
	rulesDir := flag.String("rules", "", "ruleset directory: one .cedarschema and .cedar files")
	typeMap := flag.String("types", "", "collection=EntityType pairs, comma separated, e.g. posts=Post")
	fsRuleset := flag.String("firestore-ruleset", "", "directory of a ruleset imported with `flyerbase rules import`, to try an app under its own Firestore rules; replaces -rules and -types (docs/rules-firestore.md)")
	dataDir := flag.String("data", "", "directory for the log and the files (default: a temporary one, deleted on exit)")
	urlTTL := flag.Duration("url-ttl", 15*time.Minute, "how long the signed address of a file is good for, at least 1s (docs/storage.md)")
	pgSchema := flag.String("schema", "", "Postgres schema for the projection (default: a new one per run, dropped on exit; set it with -data to keep data)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "emulator", "environment")
	db := flag.String("database", "default", "database")
	vectorsFile := flag.String("vectors", "", "vector index specs (JSON list of {collection, fields, model, dimensions}) to index and serve at POST /v1/search, embedded in process with the hash provider")
	shards := flag.Int("shards", 1, "commit log shards of the database, a power of two (ADR-0013); above 1 realtime serves document listeners only")
	fsGRPC := flag.String("firestore", "", "also serve the Firestore-compatible endpoint (gRPC and HTTP) at this address, e.g. 127.0.0.1:8080, in emulator mode (docs/firestore-api.md)")
	fsHTTP := flag.String("firestore-http", "", "with -firestore, also serve its REST and WebChannel side at this address, for the web SDK")
	checkOpenAPI := flag.Bool("check-openapi", false, "check every Data API exchange against docs/schemas/openapi/data-api.openapi.json and list mismatches at GET "+mismatchesPath+" (SDK tests)")
	natsAddr := flag.String("nats", "", "address of the log's NATS server, for commands that read the log, e.g. 127.0.0.1:4222; the host is 127.0.0.1, localhost or [::1] (default: a free port of 127.0.0.1)")
	authAddr := flag.String("auth", "", "also serve the Auth API at this address, e.g. 127.0.0.1:8099, to sign people in and to change their roles (docs/local-stack.md)")
	authConfig := flag.String("auth-config", "", "with -auth, its configuration, as for flyerbase-auth (docs/auth-api.md)")
	functionPaths := flag.String("functions", "", "files or directories with Function resources, comma separated: their triggers wake the functions that -function names")
	functionsAt := functionFlag{}
	flag.Var(functionsAt, "function", "NAME=COMMAND starts a function's program, with its port in $PORT; NAME=URL is one that runs already. Once for each function")
	flag.Parse()
	if *authConfig != "" && *authAddr == "" {
		return errors.New("-auth-config needs -auth")
	}
	functions, err := readFunctions(*project, *env, *functionPaths, functionsAt)
	if err != nil {
		return err
	}
	imported, err := loadImported(*fsRuleset, *rulesDir, *typeMap)
	if err != nil {
		return err
	}
	if imported != nil {
		*rulesDir = *fsRuleset
	}
	if *rulesDir == "" {
		return errors.New("set -rules to a ruleset directory (for a start, examples/quickstart/rules), or -firestore-ruleset to an imported one")
	}
	if *pgURL == "" && *vectorsFile != "" {
		return errors.New("-vectors needs pgvector: pass -pg with a Postgres that has it")
	}
	if *urlTTL < time.Second {
		return fmt.Errorf("-url-ttl %s: use at least 1s", *urlTTL)
	}
	types := map[string]string{}
	for _, pair := range strings.Split(*typeMap, ",") {
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return fmt.Errorf("bad -types entry %q", pair)
		}
		types[k] = v
	}
	// First of all, so that nothing is left behind if somebody has the address.
	logAt, err := listenNATS(*natsAddr)
	if err != nil {
		return err
	}
	defer func() { _ = logAt.Close() }()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dir := *dataDir
	if dir == "" {
		d, err := os.MkdirTemp("", "flyerbase-emulator-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(d) }()
		dir = d
	}
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: logAt.port(), DontListen: true, MaxPayload: commitlog.MaxPayload, JetStream: true, StoreDir: dir, NoSigs: true, NoLog: true})
	if err != nil {
		return err
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		return errors.New("nats server not ready")
	}
	defer ns.Shutdown()
	go logAt.serve(ns)
	nc, err := nats.Connect("", nats.InProcessServer(ns))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}

	if *pgURL == "" {
		url, stopPG, err := startPostgres(*dataDir)
		if err != nil {
			return err
		}
		defer stopPG()
		*pgURL = url
		// Its own Postgres keeps its files with -data, so keep the schema too.
		if *dataDir != "" && *pgSchema == "" {
			*pgSchema = "flyerbase"
		}
	}

	// The projection must start empty whenever the log does, so each run
	// gets its own schema unless both are kept.
	schema := *pgSchema
	if schema == "" {
		schema = fmt.Sprintf("flyerbase_emulator_%d", time.Now().UnixNano())
	}
	admin, err := pgxpool.New(ctx, *pgURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer admin.Close()
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+ident); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	if *pgSchema == "" {
		defer func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+ident+" CASCADE") }()
	}
	cfg, err := pgxpool.ParseConfig(*pgURL)
	if err != nil {
		return err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	defer stop() // Close waits for what still uses a connection
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	if _, err := scope.Shards(*shards); err != nil {
		return fmt.Errorf("-shards: %w", err)
	}
	log := &commitlog.Log{JS: js, Scope: scope}
	var sharded *commitlog.Sharded
	if *shards > 1 {
		if sharded, err = commitlog.NewSharded(js, scope, *shards, 0, 0); err != nil {
			return err
		}
		if err := sharded.Ensure(ctx, 1); err != nil {
			return err
		}
	} else if err := log.Ensure(ctx, 1); err != nil {
		return err
	}
	store := &projection.Store{Pool: pool, Singles: &projection.SingleIndexes{}}
	if err := store.Migrate(ctx); err != nil {
		return err
	}
	go func() {
		if err := (&projection.Supervisor{JS: js, Scope: scope, Store: store, Shards: *shards}).Run(ctx); err != nil {
			slog.Error("projection supervisor stopped", "err", err)
			stop()
		}
	}()

	watched, err := loadRules(*rulesDir)
	if err != nil {
		return err
	}
	eng := watched.eng
	var verifier caller.TokenVerifier = unsignedTokens{}
	var manifest *firestore.Manifest
	var manifests *dataapi.Manifests
	ownerToken := ""
	documents := ruledata.Loader{Log: log, Shards: sharded}
	if imported != nil {
		manifest, verifier, ownerToken = imported.manifest, imported, imported.owner
		lookups := &ruledata.Imported{From: documents}
		if err := lookups.Add(*rulesDir); err != nil {
			return err
		}
		eng.Loader, watched.lookups = lookups, lookups
		if manifests, err = dataapi.NewManifests(eng, *rulesDir); err != nil {
			return err
		}
		go manifests.Follow(ctx, rulesEvery)
	} else {
		documents.Collections = map[string]string{}
		for coll, typ := range types {
			documents.Collections[typ] = coll
		}
		eng.Loader = documents
	}
	go watched.follow(ctx, rulesEvery)
	var signIn *authService
	if *authAddr != "" {
		if signIn, err = startAuth(ctx, js, *project, *env, *authAddr, *authConfig, *dataDir, functions, verifier); err != nil {
			return err
		}
		defer signIn.close()
		verifier = signIn
	}

	api := &dataapi.API{
		Log: log, Shards: sharded, Store: store, Rules: eng, Types: types, Firestore: manifest, Manifests: manifests,
		Source:         fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", *project, *env, *db),
		Verifier:       verifier,
		AllowUnindexed: true,
	}
	if *vectorsFile != "" {
		if api.Vectors, err = startSearch(ctx, *vectorsFile, js, scope, *shards, pool); err != nil {
			return err
		}
	}
	queues := tasks.Env{JS: js, Project: *project, Env: *env, Replicas: 1}
	if err := queues.Ensure(ctx); err != nil {
		return fmt.Errorf("tasks stream: %w", err)
	}
	enqueue := &tasks.API{
		Env:      queues,
		Rules:    eng,
		Verifier: verifier,
		Source:   fmt.Sprintf("//flyerbase/projects/%s/envs/%s/tasks", *project, *env),
	}
	files, err := newFiles(ctx, filepath.Join(dir, "files"), js, eng, verifier, *project, *env, *urlTTL)
	if err != nil {
		return err
	}
	if signIn != nil {
		live := liveauth.Start(ctx, js, *project, *env, 10*time.Second)
		api.Live, enqueue.Live, files.api.Auth.Live = live, live, live
	}
	mux := http.NewServeMux()
	enqueue.Register(mux)
	if err := functions.serveTopics(ctx, mux, js, *enqueue); err != nil {
		return err
	}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope}
	defer gw.Close()
	rt := gw.Handler()
	mux.Handle("/v1/listen", rt)
	mux.Handle("/v1/connect", rt)
	data := api.Handler()
	if *checkOpenAPI {
		if data, err = checked(mux, data); err != nil {
			return err
		}
	}
	mux.Handle("/", data)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	files.register(mux, ln.Addr())
	srv := &http.Server{Handler: cors(mux), ReadHeaderTimeout: 5 * time.Second}
	srv.RegisterOnShutdown(gw.End)
	if *fsGRPC != "" {
		emu := &fsEmulator{api: api, store: store, gw: gw, watched: watched, manifests: manifests, imported: imported != nil, rulesDir: *fsRuleset}
		if imported == nil {
			emu.rulesDir = *rulesDir
		}
		if err := serveFirestore(ctx, "http://"+ln.Addr().String(), *fsGRPC, *fsHTTP, ownerToken, emu); err != nil {
			return err
		}
	} else if *fsHTTP != "" {
		return errors.New("-firestore-http needs -firestore")
	}
	// The first line on stdout is the URL, for test harnesses. The others are for
	// commands that read the log themselves. The project has a line of its own: a #
	// that is pasted into zsh begins no comment.
	fmt.Printf("http://%s\nexport FLYERBASE_NATS_URL=%s\nflyerbase commands also take: -project %s -env %s\n",
		ln.Addr(), logAt.url(), *project, *env)
	if signIn != nil {
		fmt.Printf("export FLYERBASE_AUTH_URL=%s\n", signIn.url)
	}
	functions.begin(ctx, stop, js, *shards, "http://"+reachable(ln.Addr()), signIn)
	slog.Info("flyerbase emulator", "url", "http://"+ln.Addr().String(), "nats", logAt.url(), "stream", scope.Stream(), "shards", *shards, "log", dir)
	err = drain.ServeListener(ctx, srv, ln, 5*time.Second)
	stop()
	return errors.Join(err, functions.end())
}

// unsignedTokens takes a JWT's payload, or a bare base64url payload,
// without checking any signature. An expiry that has passed is left out, so
// it doesn't end a listener: the Firebase SDKs' mockUserToken expired in
// 1970, and they would open the listener again with the same token. One that
// lies ahead ends listeners as on a real environment. Emulator only.
type unsignedTokens struct{}

func (unsignedTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	payload := token
	if parts := strings.Split(token, "."); len(parts) == 3 {
		payload = parts[1]
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil || !json.Valid(raw) {
		return nil, errors.New("token is not a JWT or a base64url JSON payload")
	}
	var claims map[string]json.RawMessage
	var exp float64
	if json.Unmarshal(raw, &claims) != nil || json.Unmarshal(claims["exp"], &exp) != nil ||
		time.Unix(int64(exp), 0).After(time.Now()) {
		return raw, nil
	}
	delete(claims, "exp")
	return json.Marshal(claims)
}

func cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match, If-None-Match, Idempotency-Key, Last-Event-ID")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "ETag")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// mismatchesPath lists, with -check-openapi, the exchanges that did not
// match the Data API's OpenAPI document.
const mismatchesPath = "/_emulator/openapi-mismatches"

// checked wraps the Data API handler with the OpenAPI check and serves the
// mismatches it found on mux.
func checked(mux *http.ServeMux, h http.Handler) (http.Handler, error) {
	spec, err := openapi.Load(schemas.DataAPI)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	found := []string{}
	mux.HandleFunc("GET "+mismatchesPath, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"mismatches": found})
	})
	return openapi.Middleware(spec, h, func(err error) {
		slog.Error("openapi", "err", err)
		mu.Lock()
		found = append(found, err.Error())
		mu.Unlock()
	}), nil
}

// serveFirestore runs the Firestore-compatible endpoint in front of the
// emulator's own Data API and realtime gateway, with the Firebase
// emulators' credentials ("Bearer owner" is an admin, or whoever ownerToken
// names). It stops with ctx.
func serveFirestore(ctx context.Context, base, grpcAddr, httpAddr, ownerToken string, emu *fsEmulator) error {
	srv := firestoreapi.New(firestoreapi.Config{Flyerbase: base, Emulator: true, OwnerToken: ownerToken})
	g := grpc.NewServer(firestoreapi.ServerOptions()...)
	srv.Register(g)
	httpH := srv.HTTPHandler()
	if emu != nil {
		httpH = emu.wrap(httpH)
	}
	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("firestore: %w", err)
	}
	mixed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		httpH.ServeHTTP(w, r)
	})
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	fs := &http.Server{
		Handler: mixed, Protocols: &protocols, ReadHeaderTimeout: 5 * time.Second,
		// Firebase's SDKs for Node put every app of a process on one connection,
		// and each app with a listener keeps a stream open. Go's own limit of
		// 250 would leave the next one waiting without an error.
		HTTP2: &http.HTTP2Config{MaxConcurrentStreams: math.MaxInt32},
	}
	go func() { _ = fs.Serve(lis) }()
	var hs *http.Server
	if httpAddr != "" {
		hl, err := net.Listen("tcp", httpAddr)
		if err != nil {
			g.Stop()
			return fmt.Errorf("firestore-http: %w", err)
		}
		hs = &http.Server{Handler: httpH, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = hs.Serve(hl) }()
		httpAddr = hl.Addr().String()
	}
	go func() {
		<-ctx.Done()
		g.Stop()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = fs.Shutdown(sctx)
		if hs != nil {
			_ = hs.Shutdown(sctx)
		}
	}()
	slog.Info("firestore endpoint", "grpc", lis.Addr().String(), "http", httpAddr,
		"hint", "FIRESTORE_EMULATOR_HOST="+lis.Addr().String())
	return nil
}
