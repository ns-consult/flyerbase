// Command flyerbase-storage serves the Storage API for one project env. See
// docs/storage.md.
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

	identity "github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/cors"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rules"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-storage")
	if err := run(); err != nil {
		slog.Error("flyerbase-storage", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	rulesURL := flag.String("rules", "http://flyerbase-rules:8181", "rules engine base URL")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect within seconds, not at token expiry (internal/liveauth)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "storage event stream replicas")
	maxSize := flag.Int64("max-size", 32<<20, "largest upload in bytes, before rules run")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer)")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebase := identity.RegisterFirebaseFlags(flag.CommandLine)
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	store := flag.String("store", "s3", "where the files are: s3, or nats for an object store in the environment's own NATS account, for few files and one replica")
	natsSize := flag.Int64("nats-size", 100<<20, "with -store nats, how many bytes the files may have together")
	publicURL := flag.String("public-url", "", "with -store nats, where callers reach "+storage.SignedPath+" of this service, such as https://app.example.com; signed addresses begin with it")
	s3Endpoint := flag.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint")
	s3Public := flag.String("s3-public-endpoint", "", "endpoint used in signed URLs, if callers reach the store at another address")
	s3Bucket := flag.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := flag.String("s3-region", "us-east-1", "S3 region")
	createBucket := flag.Bool("create-bucket", false, "create the physical bucket if it is missing (local development)")
	ownerFolders := flag.String("owner-folders", "users", "comma-separated top-level folders whose second segment is the owner's uid, e.g. users,flyers")
	pathList := flag.String("paths", "", "comma-separated paths that name parts of a file's path for the rules, e.g. /tenants/{tenantId}/{rest=**}")
	firebaseRuleset := flag.String("firebase-ruleset", "", "directory of the ruleset that flyerbase rules import made of a storage.rules file, and that the rules engine serves (docs/rules-storage.md); empty if the rules are written by hand")
	listTime := flag.Duration("list-time", 5*time.Second, "how long a listing looks for files that the caller may read before it ends its page early (0 is no limit)")
	corsList := flag.String("cors-origins", "", cors.Usage)
	firebaseBuckets := flag.String("firebase-buckets", "", "comma-separated pairs of the bucket that Firebase's own SDK asks for and the one that it gets, e.g. shop.appspot.com=uploads (docs/storage.md); empty leaves that SDK out")
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	paths, err := storage.ParsePaths(*pathList)
	if err != nil {
		return fmt.Errorf("-paths: %w", err)
	}
	var firebasePaths *storagerules.Matcher
	if *firebaseRuleset != "" {
		if firebasePaths, err = storagerules.Load(*firebaseRuleset); err != nil {
			return fmt.Errorf("-firebase-ruleset: %w", err)
		}
	}
	corsOrigins, err := cors.Parse(*corsList)
	if err != nil {
		return err
	}
	sdkBuckets, err := storage.ParseFirebaseBuckets(*firebaseBuckets)
	if err != nil {
		return fmt.Errorf("-firebase-buckets: %w", err)
	}
	if err := firebase.Check(*issuer); err != nil {
		return err
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	if *s3Bucket == "" {
		*s3Bucket = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	key, secret := os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY")
	if *store != "s3" && *store != "nats" {
		return errors.New("-store is s3 or nats")
	}
	if *store == "s3" && (key == "" || secret == "") {
		return errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
	}

	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-storage")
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

	var blobs storage.Blobs
	var signed http.Handler
	pageKey := []byte(secret) // what all instances have
	if *store == "nats" {
		files, err := storage.NewNATSStore(ctx, js, *project, *env, *replicas, *natsSize)
		if err != nil {
			return fmt.Errorf("the store in NATS: %w", err)
		}
		files.BaseURL = func(context.Context) string { return strings.TrimSuffix(*publicURL, "/") }
		blobs, signed, pageKey = files, files, files.Secret()
	} else {
		s3 := storage.NewS3(storage.S3Config{
			Endpoint: *s3Endpoint, PublicEndpoint: *s3Public, Region: *s3Region, Bucket: *s3Bucket,
			AccessKey: key, SecretKey: secret,
		})
		if *createBucket {
			if err := s3.EnsureBucket(ctx); err != nil {
				return fmt.Errorf("bucket: %w", err)
			}
		}
		blobs = s3
	}
	auth := caller.Authenticator{TrustPayloadHeader: *trustHeader}
	var flyerbaseTokens *authn.Verifier
	if *issuer != "" {
		flyerbaseTokens = &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL}
	}
	firebase.Apply(&auth, js, *project, *env, flyerbaseTokens)
	if *liveRoles {
		auth.Live = liveauth.Start(ctx, js, *project, *env, 10*time.Second)
	}
	api := &storage.API{
		Blobs: blobs, Rules: &rules.Client{BaseURL: *rulesURL}, Auth: auth, JS: js,
		Project: *project, Env: *env, MaxSize: *maxSize,
		Source:       fmt.Sprintf("//flyerbase/projects/%s/envs/%s/storage", *project, *env),
		OwnerFolders: strings.Split(*ownerFolders, ","),
		Paths:        paths,
		Firebase:     firebasePaths,
		ListTime:     *listTime,
		PageKey:      pageKey,
	}
	if err := api.Ensure(ctx, *replicas); err != nil {
		return fmt.Errorf("stream: %w", err)
	}

	pages := cors.Rule{
		Origins: corsOrigins,
		Methods: []string{"GET", "PUT", "POST", "DELETE"},
		Headers: []string{"Authorization", "Content-Type", authn.AppCheckHeader},
	}
	if len(sdkBuckets) > 0 {
		api.FirebaseBuckets = sdkBuckets
		pages.Methods = append(pages.Methods, "PATCH") // so that a page can read why it is refused
		pages.Headers = append(pages.Headers,
			"Range", "X-Firebase-Storage-Version", "X-Firebase-GMPID",
			"X-Goog-Upload-Protocol", "X-Goog-Upload-Command", "X-Goog-Upload-Offset",
			"X-Goog-Upload-Header-Content-Length", "X-Goog-Upload-Header-Content-Type",
		)
		pages.Expose = append(pages.Expose,
			"X-Goog-Upload-URL", "X-Goog-Upload-Status", "X-Goog-Upload-Size-Received",
		)
	}
	handler := api.Handler()
	if signed != nil {
		mux := http.NewServeMux()
		mux.Handle(storage.SignedPath, signed)
		mux.Handle("/", handler)
		handler = mux
	}
	srv := &http.Server{Addr: *addr, Handler: pages.Handler(telemetry.WithMetrics(handler)), ReadHeaderTimeout: 5 * time.Second}
	slog.InfoContext(ctx, "listening", "addr", *addr, "bucket", *s3Bucket)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}
