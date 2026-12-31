// Command flyerbase-data serves the Data API for one database and runs its
// projection materializer. See docs/data-api.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/cors"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/diagnose"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/erasure"
	"github.com/ns-consult/flyerbase/internal/functionlogs"
	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/jobs"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/pgconnect"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/statebackup"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/topics"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-data")
	if err := run(); err != nil {
		slog.Error("flyerbase-data", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	pgURL := flag.String("pg", "", "Postgres URL for the projection")
	rulesURL := flag.String("rules", "http://flyerbase-rules:8181", "rules engine base URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	db := flag.String("database", "default", "database")
	replicas := flag.Int("replicas", 1, "commit log stream replicas")
	shards := flag.Int("shards", 1, "commit log shards of the database, a power of two (ADR-0013); every replica must use the same number, and it cannot change once the database has data")
	fsRuleset := flag.String("firestore-ruleset", "", "directory of a ruleset imported with `flyerbase rules import`, for its paths.json; replaces -types (docs/rules-firestore.md)")
	typeMap := flag.String("types", "", "collection=EntityType pairs, comma separated, e.g. posts=Post,events=Event")
	approvals := flag.String("approvals", "", "collection whose new documents are approvals (approval.v1.granted / denied events), e.g. approvals")
	materialize := flag.Bool("materialize", true, "run the projection materializer in this process")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer); bearer tokens are verified against its JWKS")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebase := auth.RegisterFirebaseFlags(flag.CommandLine)
	indexFile := flag.String("indexes", "", "composite indexes in firestore.indexes.json format")
	allowUnindexed := flag.Bool("allow-unindexed", false, "run queries that need a composite index that is not declared (development only)")
	archiveOn := flag.Bool("archive", false, "copy the commit log to object storage and replay it into new generations (run in one replica, with -materialize)")
	s3Endpoint := flag.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint of the log archive")
	s3Bucket := flag.String("s3-bucket", "", "archive bucket (default fb-{project}-{env}-log)")
	s3Region := flag.String("s3-region", "us-east-1", "S3 region")
	archivePrefix := flag.String("archive-prefix", "log", "key prefix of the archive in the bucket")
	archiveEvery := flag.Duration("archive-max-age", 5*time.Minute, "with -archive, the longest an event waits for its copy in the archive: what can be lost if every NATS volume is")
	stateOn := flag.Bool("state-backup", false, "copy the environment's other streams (accounts, flags, hosting releases, schedules, tasks, push registry, erasure ledger) to the archive bucket whenever they have changed; run in one replica (docs/archive.md)")
	statePrefix := flag.String("state-prefix", statebackup.DefaultPrefix, "with -state-backup, the key prefix of the copies in the bucket")
	stateEvery := flag.Duration("state-every", statebackup.DefaultEvery, "with -state-backup, how often to look for changes: what can be lost if every NATS volume is. Streams over 64 MiB are copied at most every hour")
	stateKeep := flag.Duration("state-keep", statebackup.DefaultKeep, "with -state-backup, how long a copy stays after a newer one is there: all of the last hour's, then the last of each hour, and after a day the last of each day")
	icebergOn := flag.Bool("iceberg", false, "with -archive, register each archived segment in an Iceberg table (SQL catalog in -pg; warehouse s3://{bucket}/iceberg) for DuckDB, Spark and Trino (internal/archive/lakehouse)")
	erasureOn := flag.Bool("erasure", false, "run the erasure worker (ADR-0014, docs/erasure.md): erase the documents that `flyerbase erase` requests and secure-delete their earlier commit log events; run in exactly one replica, with -materialize")
	erasureBucket := flag.String("erasure-storage-bucket", "", "with -erasure, the storage service's physical bucket (its -s3-bucket), reached at -s3-endpoint with the same S3 credentials as the archive: erase objects named by the personal map and in users' owner folders; empty leaves objects as a residual")
	kcIssuer := flag.String("erasure-keycloak-issuer", "", "with -erasure, a Keycloak realm issuer (https://{host}/realms/{realm}) whose users the worker deletes through the admin API, signing in as -erasure-keycloak-client with the secret in $KEYCLOAK_ERASURE_CLIENT_SECRET")
	kcClient := flag.String("erasure-keycloak-client", "flyerbase-erasure", "with -erasure-keycloak-issuer, the confidential client with the realm-management manage-users role")
	ownerFolders := flag.String("owner-folders", "users", "with -erasure-storage-bucket, the storage service's -owner-folders")
	compactOn := flag.Bool("compact", false, "with -archive, compact the commit log: below the archived sequence keep only each document's latest event (deletes stay as tombstones), so the stream grows with live documents, not with time (docs/archive.md)")
	compactKeep := flag.Duration("compact-keep", 7*24*time.Hour, "with -compact, keep full history in the stream for this long")
	compactEvery := flag.Duration("compact-interval", 10*time.Minute, "with -compact, time between compaction passes")
	jsStorage := flag.String("jetstream-storage", "", "size of the JetStream file storage volume, such as 10Gi, reported as flyerbase_jetstream_storage_limit_bytes for the disk alert (default: the account's storage limit, if any)")
	hibernateOn := flag.Bool("hibernate", false, "stamp projection activity so an idle database can hibernate, and start without the database (internal/hibernate)")
	vectorsFile := flag.String("vectors", "", "vector index specs (JSON list of {collection, fields, model, dimensions}) that POST /v1/search reads; the first Spec listed for a collection serves it (internal/vectors)")
	indexVectors := flag.Bool("index-vectors", false, "also keep the -vectors indexes up to date from the log; run in exactly one replica")
	modelgwURL := flag.String("modelgw", "http://flyerbase-modelgw:8080", "model gateway base URL, for -vectors embeddings")
	authURL := flag.String("auth", "", "Auth API base URL, where -vectors exchanges the service account token for a workload token")
	saToken := flag.String("sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience flyerbase-auth), for -vectors")
	governanceJSON := flag.String("governance", "", `collection -> {"sensitivity", "purpose": [...]} as JSON, stamped on the collection's document events (data product contracts, docs/contracts.md)`)
	jobsOn := flag.Bool("jobs", false, "also serve /v1/jobs/, to start, watch and cancel runs of jobs, which the dispatcher runs (docs/jobs.md)")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect within seconds, not at token expiry (internal/liveauth)")
	sharesFile := flag.String("shares", "", "JSON file of the collections this environment shares read-only with other project environments (ADR-0019, docs/adr/0019-cross-project-sharing.md); reloaded every -shares-interval, so removing a share revokes it")
	sharesEvery := flag.Duration("shares-interval", 10*time.Second, "how often -shares is reloaded")
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	embedRealtime := flag.Bool("realtime", false, "also serve realtime listeners (GET /v1/listen, /v1/connect) from this process, as flyerbase-realtime does; for small installs (docs/install-minimal.md)")
	rtHeartbeat := flag.Duration("heartbeat", 15*time.Second, "with -realtime: sync event interval on idle listeners")
	rtMaxDuration := flag.Duration("max-duration", time.Hour, "with -realtime: close SSE listeners after this long so clients reconnect with a fresh token")
	rtOrigins := flag.String("ws-origins", "", "with -realtime: comma-separated page origins (host patterns) allowed to open a WebSocket; empty allows any")
	rtMaxDocuments := flag.Int("max-documents", 10000, "with -realtime: documents a listener with documents=all may hold in memory; past it the listener ends with an error")
	rtMaxTargets := flag.Int("ws-max-listeners", 100, "with -realtime: listeners per WebSocket connection")
	rtBuffer := flag.Int("buffer", 10000, "with -realtime: recent document events kept in memory for listeners")
	logStore := flag.String("log-store", "", "address of the log store of deploy/observability/logs, such as http://victoria-logs.observability:9428; with it, GET /v1/functions/{name}/logs gives what a function wrote to people with the permission logs:read, which the role admin has (docs/observability.md)")
	diagnoseOn := flag.Bool("diagnose", false, "serve read-only MCP tools at /v1/diagnose that say where work is stuck, to people with the permission logs:read, which the role admin has (docs/observability.md)")
	corsList := flag.String("cors-origins", "", cors.Usage)
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	corsOrigins, err := cors.Parse(*corsList)
	if err != nil {
		return err
	}
	if err := firebase.Check(*issuer); err != nil {
		return err
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}

	types, err := parseTypes(*typeMap)
	if err != nil {
		return err
	}
	rulesClient := &rules.Client{BaseURL: *rulesURL}
	var manifest *firestore.Manifest
	var manifests *dataapi.Manifests
	if *fsRuleset != "" {
		if manifests, err = dataapi.NewManifests(rulesClient, *fsRuleset); err != nil {
			return err
		}
		manifest = manifests.Live()
	}
	specs, err := loadVectorSpecs(*vectorsFile)
	if err != nil {
		return err
	}
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-data")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := natsconn.JetStream(nc)
	if err != nil {
		return err
	}
	pool, err := pgconnect.New(ctx, *pgURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	// Close waits for the connections in use, so what uses them has to be told first,
	// also when the start fails further down.
	defer cancel()

	if err := checkShards(*shards); err != nil {
		return err
	}
	log := &commitlog.Log{JS: js, Scope: scope}
	var sharded *commitlog.Sharded
	if *shards > 1 {
		if sharded, err = commitlog.NewSharded(js, scope, *shards, 0, 0); err != nil {
			return err
		}
		if err := sharded.Ensure(ctx, *replicas); err != nil {
			return fmt.Errorf("streams: %w", err)
		}
	} else if err := log.Ensure(ctx, *replicas); err != nil {
		return fmt.Errorf("stream: %w", err)
	}
	if *stateOn {
		bucket := *s3Bucket
		if bucket == "" {
			bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
		}
		w := &statebackup.Worker{Every: *stateEvery, Keep: *stateKeep, Env: statebackup.Env{JS: js, Project: *project, Env: *env, Prefix: *statePrefix,
			Store: storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
				AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})}}
		if err := w.Check(); err != nil {
			return err
		}
		go func() { _ = w.Run(ctx) }()
	}
	store := &projection.Store{Pool: pool, Singles: &projection.SingleIndexes{}}
	var archStore archive.Store           // the log archive, with -archive
	var archTable erasure.Table           // its Iceberg table, with -iceberg
	var indexes func() *query.IndexConfig // the -indexes file as it is now
	if *indexFile != "" {
		if indexes, err = watchIndexes(ctx, *indexFile, 5*time.Second); err != nil {
			return err
		}
	}
	var governance map[string]dataapi.Governance
	if *governanceJSON != "" {
		if governance, err = dataapi.ParseGovernance([]byte(*governanceJSON)); err != nil {
			return err
		}
	}
	// startProjection migrates the database and starts the materializers.
	startProjection := func() error {
		if err := store.Migrate(ctx); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		if *materialize {
			// One materializer per active generation, so a rebuild started with
			// `flyerbase projection rebuild` is picked up here, and the previous
			// generation keeps running for rollback until it is dropped.
			sup := &projection.Supervisor{JS: js, Scope: scope, Store: store, Indexes: indexes, Shards: *shards}
			if *archiveOn {
				bucket := *s3Bucket
				if bucket == "" {
					bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
				}
				s3 := storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
					AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})
				sup.Archive, sup.ArchivePrefix = s3, *archivePrefix
				archStore = s3
				// One archiver per shard stream (one for an unsharded database).
				var arcs []*archive.Archiver
				for _, sh := range shardList(scope, *shards) {
					arcs = append(arcs, &archive.Archiver{JS: js, Scope: scope, Shard: sh, Store: s3, Prefix: *archivePrefix, MaxAge: *archiveEvery})
				}
				if *icebergOn {
					tbl, err := logTable(ctx, *pgURL, bucket, scope, s3Config{endpoint: *s3Endpoint, region: *s3Region,
						key: os.Getenv("S3_ACCESS_KEY_ID"), secret: os.Getenv("S3_SECRET_ACCESS_KEY")})
					if err != nil {
						return err
					}
					archTable = tbl
					// Every shard's archiver registers into the one table.
					for _, arc := range arcs {
						arc.Table = tbl
					}
				}
				if *compactOn {
					for _, sh := range shardList(scope, *shards) {
						c := &archive.Compactor{JS: js, Scope: scope, Shard: sh, Store: s3, Prefix: *archivePrefix,
							Keep: *compactKeep, Interval: *compactEvery}
						go func() { _ = c.Run(ctx) }()
					}
				}
				for _, arc := range arcs {
					go arc.Keep(ctx)
				}
			}
			go func() {
				if err := sup.Run(ctx); err != nil {
					slog.ErrorContext(ctx, "projection supervisor stopped", "err", err)
					stop()
				}
			}()
		} else {
			gen, err := store.Live(ctx)
			if err != nil {
				return err
			}
			go func() { // a build can take minutes, and nothing here waits for it
				if err := store.EnsureLayout(ctx, gen); err != nil && ctx.Err() == nil {
					slog.ErrorContext(ctx, "indexes", "err", err)
				}
			}()
			go (&projection.IndexBuilder{Store: store, Indexes: indexes}).Run(ctx)
		}
		return nil
	}
	if *compactOn && (!*archiveOn || !*materialize) {
		return errors.New("-compact needs -archive (and -materialize)")
	}
	storageLimit, err := parseSize(*jsStorage)
	if err != nil {
		return fmt.Errorf("-jetstream-storage: %w", err)
	}
	usage := &commitlog.Usage{JS: js, Limit: storageLimit, Env: subject.EnvStreams(*project, *env)}
	for _, sh := range shardList(scope, *shards) {
		if sh.N > 1 {
			usage.Streams = append(usage.Streams, sh.Stream())
		} else {
			usage.Streams = append(usage.Streams, scope.Stream())
		}
	}
	go usage.Run(ctx)
	var search *dataapi.Search
	if *icebergOn && (!*archiveOn || !*materialize) {
		return errors.New("-iceberg needs -archive (and -materialize)")
	}
	if len(specs) > 0 {
		vo := vectorOpts{modelgwURL: *modelgwURL, authURL: *authURL, saToken: *saToken, trustHeader: *trustHeader}
		if search, err = searchFor(pool, specs, vo); err != nil {
			return err
		}
		if *indexVectors {
			if err := startVectors(ctx, js, scope, *shards, pool, specs, vo); err != nil {
				return err
			}
		}
	} else if *indexVectors {
		return errors.New("-index-vectors needs -vectors")
	}
	if err := startProjection(); err != nil {
		if !*hibernateOn || !dataapi.Unavailable(err) {
			return err
		}
		// The database is hibernated: serve now (reads answer 503 and wake
		// it) and start the projection once it is back.
		slog.WarnContext(ctx, "projection database unavailable; waiting for it", "err", err)
		go func() {
			for ctx.Err() == nil {
				time.Sleep(5 * time.Second)
				err := startProjection()
				if err == nil {
					slog.InfoContext(ctx, "projection database is back")
					return
				}
				if !dataapi.Unavailable(err) {
					slog.ErrorContext(ctx, "projection", "err", err)
					stop()
					return
				}
			}
		}()
	}
	if manifests != nil {
		go manifests.Follow(ctx, 5*time.Second)
	}
	api := &dataapi.API{
		Log: log, Shards: sharded, Store: store, Rules: rulesClient, Types: types, Firestore: manifest, Manifests: manifests,
		Source:             fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", *project, *env, *db),
		TrustPayloadHeader: *trustHeader,
		IndexesNow:         declaredIndexes(indexes), AllowUnindexed: *allowUnindexed,
		Vectors: search, Governance: governance,
	}
	if *approvals != "" {
		api.Domain = map[string]dataapi.DomainEvents{*approvals: dataapi.ApprovalEvents}
	}
	if *issuer != "" {
		api.Verifier = firebase.Verifier(js, *project, *env, &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL})
	}
	api.AppCheck, api.RequireAppCheck = firebase.AppCheckVerifier(), *firebase.RequireAppCheck
	if *sharesFile != "" {
		if err := api.UseShares(ctx, *sharesFile, *sharesEvery, func(f string, a ...any) { slog.InfoContext(ctx, fmt.Sprintf(f, a...)) }); err != nil {
			return fmt.Errorf("-shares: %w", err)
		}
	}
	var users *liveauth.Watcher
	if *liveRoles {
		users = liveauth.Start(ctx, js, *project, *env, 10*time.Second)
		api.Live = users
	}
	if *hibernateOn {
		kv, err := hibernate.Ensure(ctx, js, *project, *env, *replicas)
		if err != nil {
			return fmt.Errorf("hibernate bucket: %w", err)
		}
		api.Activity = &hibernate.Tracker{KV: kv}
	}
	if *erasureOn {
		if !*materialize {
			return errors.New("-erasure runs beside -materialize, in the one replica that runs the archive")
		}
		w := &erasure.Worker{
			Ledger:     erasure.Ledger{JS: js, Project: *project, Env: *env, Replicas: *replicas},
			Eraser:     &erasure.Eraser{API: api, JS: js, Scope: scope, Shards: *shards, Archive: archStore, Prefix: *archivePrefix, Table: archTable},
			Map:        &erasure.Map{Store: api.Store, Governance: governance},
			Projection: api.Store,
			Messaging:  &messaging.Env{JS: js, Project: *project, Env: *env},
			Identity:   &auth.Directory{JS: js, Project: *project, Env: *env, Source: "//flyerbase/erasure"},
		}
		if *kcIssuer != "" {
			w.Upstreams = []*auth.KeycloakAdmin{{Issuer: *kcIssuer, ClientID: *kcClient, ClientSecret: os.Getenv("KEYCLOAK_ERASURE_CLIENT_SECRET")}}
		}
		if *erasureBucket != "" {
			w.Storage = &storage.API{JS: js, Project: *project, Env: *env, Source: "//flyerbase/erasure",
				OwnerFolders: strings.Split(*ownerFolders, ","),
				Blobs: storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *erasureBucket,
					AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})}
		}
		go func() {
			for ctx.Err() == nil {
				if err := w.Run(ctx); err != nil {
					slog.ErrorContext(ctx, "erasure worker stopped; restarting", "err", err)
					time.Sleep(5 * time.Second)
				}
			}
		}()
		// Hourly, drop the details of requests past their completeBy, so
		// the ledger keeps only records that name no one.
		go func() {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				if n, err := w.Ledger.Sweep(ctx, time.Now()); err != nil {
					slog.ErrorContext(ctx, "erasure ledger sweep", "err", err)
				} else if n > 0 {
					slog.InfoContext(ctx, "erasure ledger sweep", "removed", n)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	// Task queues: POST /v1/queues/{queue}/tasks, beside the documents.
	queues := tasks.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := queues.Ensure(ctx); err != nil {
		return fmt.Errorf("tasks stream: %w", err)
	}
	// Topics: POST /v1/topics/{topic}/messages.
	published := topics.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := published.Ensure(ctx); err != nil {
		return fmt.Errorf("topics stream: %w", err)
	}
	enqueue := routes{&tasks.API{Env: queues, Rules: api.Rules, Verifier: api.Verifier, TrustPayloadHeader: *trustHeader, Live: api.Live,
		Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/tasks", *project, *env)},
		&topics.API{Env: published, Rules: api.Rules, Verifier: api.Verifier, TrustPayloadHeader: *trustHeader, Live: api.Live,
			Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/topics", *project, *env)}}
	if *jobsOn {
		runs := jobs.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
		if err := runs.Ensure(ctx); err != nil {
			return fmt.Errorf("jobs: %w", err)
		}
		enqueue = append(enqueue, &jobs.API{Env: runs, Rules: api.Rules, Verifier: api.Verifier, TrustPayloadHeader: *trustHeader, Live: api.Live,
			Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/jobs", *project, *env)})
	}
	if *logStore != "" {
		enqueue = append(enqueue, &functionlogs.API{Store: *logStore, Project: *project, Env: *env,
			Auth: caller.Authenticator{Verifier: api.Verifier, TrustPayloadHeader: *trustHeader, Live: api.Live,
				AppCheck: api.AppCheck, RequireAppCheck: api.RequireAppCheck}})
	}
	if *diagnoseOn {
		enqueue = append(enqueue, &diagnose.API{
			Env: diagnose.Env{JS: js, Scope: scope, Shards: *shards, Applied: func(ctx context.Context, shard int) (uint64, error) {
				if *shards == 1 {
					return store.LiveApplied(ctx)
				}
				gen, err := store.Live(ctx)
				if err != nil {
					return 0, err
				}
				return store.ShardApplied(ctx, gen, shard)
			}},
			Auth: caller.Authenticator{Verifier: api.Verifier, TrustPayloadHeader: *trustHeader, Live: api.Live,
				AppCheck: api.AppCheck, RequireAppCheck: api.RequireAppCheck}})
	}
	var gw *realtime.Gateway
	if *embedRealtime {
		gw = realtimeGateway(api, js, scope, users, realtimeOptions{heartbeat: *rtHeartbeat, maxDuration: *rtMaxDuration,
			origins: *rtOrigins, maxTargets: *rtMaxTargets, buffer: *rtBuffer, maxDocuments: *rtMaxDocuments})
		defer gw.Close()
	}
	pages := cors.Rule{
		Origins: corsOrigins,
		Methods: []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		Headers: []string{"Authorization", "Content-Type", "If-Match", dataapi.HeaderIdempotencyKey, authn.AppCheckHeader},
	}
	if gw != nil {
		pages.Headers = append(pages.Headers, "Last-Event-ID")
	}
	mux := dataMux(api, enqueue, gw)
	if indexes != nil {
		mux.Handle("GET /indexes", indexesNow(indexes, store))
	}
	srv := &http.Server{Addr: *addr, Handler: pages.Handler(mux), ReadHeaderTimeout: 5 * time.Second}
	if gw != nil {
		srv.RegisterOnShutdown(gw.End)
	}
	slog.InfoContext(ctx, "listening", "addr", *addr, "stream", scope.Stream())
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}

func parseTypes(s string) (map[string]string, error) {
	out := map[string]string{}
	if s == "" {
		return out, nil
	}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("bad -types entry %q", pair)
		}
		out[k] = v
	}
	return out, nil
}
