// Command flyerbase-hosting serves Hosting sites (docs/hosting.md): it
// follows the env's hosting stream and serves each host's channel from the
// release files in the env bucket.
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
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-hosting")
	if err := run(); err != nil {
		slog.Error("flyerbase-hosting", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address for sites")
	adminAddr := flag.String("admin-addr", ":9090", "listen address for /healthz and /metrics")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "hosting stream replicas")
	hosts := flag.String("hosts", "", "comma-separated host=site/channel, e.g. www.example.com=www/live")
	previewDomain := flag.String("preview-domain", "", "also serve {site}--{channel}.{domain}")
	functionURL := flag.String("function-url", "", "URL of a Function for rewrites, with {name}, e.g. http://{name}.fb-demo-dev.svc.cluster.local")
	cacheBytes := flag.Int64("cache-bytes", 256<<20, "in-memory file cache size")
	store := flag.String("store", "s3", "where release files are: s3, or nats for an object store in the environment's NATS account")
	s3Endpoint := flag.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint")
	s3Bucket := flag.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := flag.String("s3-region", "us-east-1", "S3 region")
	deployAddr := flag.String("deploy-addr", "", "listen address for the deploy API, e.g. :8081 (default none); needs -issuer")
	issuer := flag.String("issuer", "", "issuer of deploy tokens (the Auth API's -issuer)")
	audience := flag.String("audience", "", "audience of the environment's other tokens (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	flag.Parse()

	targets, err := parseHosts(*hosts)
	if err != nil {
		return err
	}
	if len(targets) == 0 && *previewDomain == "" {
		return errors.New("set -hosts or -preview-domain")
	}
	if *functionURL != "" && !strings.Contains(*functionURL, "{name}") {
		return errors.New("-function-url must contain {name}")
	}
	if *deployAddr != "" && *issuer == "" {
		return errors.New("-deploy-addr needs -issuer")
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	if *s3Bucket == "" {
		*s3Bucket = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	key, secret := os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY")
	if *store != "s3" && *store != "nats" {
		return fmt.Errorf("-store is s3 or nats, not %q", *store)
	}
	if *store == "s3" && (key == "" || secret == "") {
		return errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
	}

	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-hosting")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	var blobs hosting.Blobs = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *s3Bucket,
		AccessKey: key, SecretKey: secret})
	if *store == "nats" {
		if blobs, err = hosting.NewNATSBlobs(ctx, js, *project, *env, *replicas); err != nil {
			return fmt.Errorf("hosting store: %w", err)
		}
	}
	he := hosting.Env{JS: js, Blobs: blobs, Project: *project, Env: *env, Replicas: *replicas}
	if err := he.Ensure(ctx); err != nil {
		return fmt.Errorf("hosting stream: %w", err)
	}
	srv := &hosting.Server{Env: he, Hosts: targets, PreviewDomain: strings.ToLower(*previewDomain), CacheBytes: *cacheBytes}
	if *functionURL != "" {
		tmpl := *functionURL
		srv.FunctionURL = func(name string) string { return strings.ReplaceAll(tmpl, "{name}", name) }
	}
	go func() {
		for ctx.Err() == nil {
			if err := srv.Run(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "hosting follower stopped; restarting", "err", err)
				time.Sleep(2 * time.Second)
			}
		}
	}()

	admin := http.NewServeMux()
	admin.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-srv.Ready():
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "catching up", http.StatusServiceUnavailable)
		}
	})
	admin.Handle("GET /metrics", telemetry.MetricsHandler())
	servers := []*http.Server{
		{Addr: *addr, Handler: srv, ReadHeaderTimeout: 5 * time.Second},
		{Addr: *adminAddr, Handler: admin, ReadHeaderTimeout: 5 * time.Second},
	}
	if *deployAddr != "" {
		api := &hosting.DeployAPI{Env: he, Verifier: &authn.Verifier{Issuer: *issuer, Audience: deploytoken.Audience(*audience), JWKSURL: *jwksURL}}
		servers = append(servers, &http.Server{Addr: *deployAddr, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second})
	}
	slog.InfoContext(ctx, "listening", "sites", *addr, "admin", *adminAddr, "deploy", *deployAddr, "hosts", len(targets), "preview", *previewDomain)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.ServeAll(told, grace, servers...)
}

// parseHosts reads host=site/channel pairs.
func parseHosts(s string) (map[string]hosting.Target, error) {
	out := map[string]hosting.Target{}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		host, target, ok := strings.Cut(pair, "=")
		site, channel, ok2 := strings.Cut(target, "/")
		if !ok || !ok2 || host == "" {
			return nil, fmt.Errorf("-hosts: %q is not host=site/channel", pair)
		}
		if err := hosting.ValidName("site", site); err != nil {
			return nil, fmt.Errorf("-hosts: %w", err)
		}
		if err := hosting.ValidName("channel", channel); err != nil {
			return nil, fmt.Errorf("-hosts: %w", err)
		}
		out[strings.ToLower(host)] = hosting.Target{Site: site, Channel: channel}
	}
	return out, nil
}
