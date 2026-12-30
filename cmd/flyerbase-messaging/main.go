// Command flyerbase-messaging is the Messaging API (docs/messaging.md): the
// device registry and sends over HTTP, authorized by the rules engine, and
// the workers that deliver sends through Web Push, FCM and APNs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	identity "github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-messaging")
	if err := run(); err != nil {
		slog.Error("flyerbase-messaging", "err", err)
		os.Exit(1)
	}
}

type providerFlags struct {
	vapidKeyFile, vapidSubject                    string
	fcmProject, fcmCredentials                    string
	apnsKeyFile, apnsKeyID, apnsTeamID, apnsTopic string
	apnsSandbox, allowHTTPPush                    bool
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	rulesURL := flag.String("rules", "http://flyerbase-rules:8181", "rules engine base URL")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect within seconds, not at token expiry (internal/liveauth)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "messaging stream replicas")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer)")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebase := identity.RegisterFirebaseFlags(flag.CommandLine)
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	workers := flag.Int("workers", 1, "delivery workers in this process")
	var pf providerFlags
	flag.StringVar(&pf.vapidKeyFile, "vapid-key-file", "", "Web Push: file with the VAPID private key (base64url P-256 scalar)")
	flag.StringVar(&pf.vapidSubject, "vapid-subject", "", "Web Push: contact for push services, mailto: or https:")
	flag.BoolVar(&pf.allowHTTPPush, "webpush-allow-http", false, "Web Push: allow http endpoints (tests only)")
	flag.StringVar(&pf.fcmProject, "fcm-project", "", "FCM: Firebase project id")
	flag.StringVar(&pf.fcmCredentials, "fcm-credentials-file", "", "FCM: service account key file (default: Application Default Credentials)")
	flag.StringVar(&pf.apnsKeyFile, "apns-key-file", "", "APNs: .p8 key file")
	flag.StringVar(&pf.apnsKeyID, "apns-key-id", "", "APNs: key id")
	flag.StringVar(&pf.apnsTeamID, "apns-team-id", "", "APNs: team id")
	flag.StringVar(&pf.apnsTopic, "apns-topic", "", "APNs: app bundle id")
	flag.BoolVar(&pf.apnsSandbox, "apns-sandbox", false, "APNs: use the sandbox")
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	if err := firebase.Check(*issuer); err != nil {
		return err
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	providers, err := buildProviders(ctx, pf)
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, "flyerbase-messaging")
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
	source := fmt.Sprintf("//flyerbase/projects/%s/envs/%s/messaging", *project, *env)
	me := messaging.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas, Source: source}
	if err := me.Ensure(ctx); err != nil {
		return fmt.Errorf("messaging streams: %w", err)
	}
	// The workers are told to stop as soon as the program is, and it waits for
	// them as it does for the requests, so that they can hand back what they
	// aren't through with.
	deliver := func() {
		w := &messaging.Worker{Env: me, Providers: providers}
		for told.Err() == nil {
			if err := w.Run(told); err != nil && told.Err() == nil {
				slog.ErrorContext(ctx, "messaging worker stopped; restarting", "err", err)
				select {
				case <-time.After(2 * time.Second):
				case <-told.Done():
				}
			}
		}
	}

	api := &messaging.API{Env: me, Rules: &rules.Client{BaseURL: *rulesURL}, Source: source, TrustPayloadHeader: *trustHeader}
	if *issuer != "" {
		api.Verifier = firebase.Verifier(js, *project, *env, &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL})
	}
	api.AppCheck, api.RequireAppCheck = firebase.AppCheckVerifier(), *firebase.RequireAppCheck
	if *liveRoles {
		api.Live = liveauth.Start(ctx, js, *project, *env, 10*time.Second)
	}
	mux := http.NewServeMux()
	api.Register(mux)
	if wp, ok := providers[messaging.WebPush].(*messaging.WebPushProvider); ok {
		// Browsers subscribe with this key.
		pub := wp.PublicKey()
		mux.HandleFunc("GET /v1/messaging/webpush/key", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, "{\"applicationServerKey\":%q}\n", pub)
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	names := make([]string, 0, len(providers))
	for n := range providers {
		names = append(names, n)
	}
	slog.InfoContext(ctx, "listening", "addr", *addr, "providers", names, "workers", *workers)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace, slices.Repeat([]func(){deliver}, max(*workers, 0))...)
}

// buildProviders configures each provider whose flags are set.
func buildProviders(ctx context.Context, f providerFlags) (map[string]messaging.Provider, error) {
	out := map[string]messaging.Provider{}
	if f.vapidKeyFile != "" {
		raw, err := os.ReadFile(f.vapidKeyFile)
		if err != nil {
			return nil, err
		}
		key, err := messaging.ParseVAPIDKey(string(raw))
		if err != nil {
			return nil, err
		}
		if f.vapidSubject == "" {
			return nil, errors.New("-vapid-subject is required with -vapid-key-file")
		}
		out[messaging.WebPush] = &messaging.WebPushProvider{Key: key, Subject: f.vapidSubject, AllowHTTP: f.allowHTTPPush}
	}
	if f.fcmProject != "" {
		var creds []byte
		if f.fcmCredentials != "" {
			var err error
			if creds, err = os.ReadFile(f.fcmCredentials); err != nil {
				return nil, err
			}
		}
		p, err := messaging.NewFCMProvider(ctx, f.fcmProject, creds)
		if err != nil {
			return nil, err
		}
		out[messaging.FCM] = p
	}
	if f.apnsKeyFile != "" {
		raw, err := os.ReadFile(f.apnsKeyFile)
		if err != nil {
			return nil, err
		}
		key, err := messaging.ParseAPNsKey(raw)
		if err != nil {
			return nil, err
		}
		if f.apnsKeyID == "" || f.apnsTeamID == "" || f.apnsTopic == "" {
			return nil, errors.New("-apns-key-id, -apns-team-id and -apns-topic are required with -apns-key-file")
		}
		p := &messaging.APNsProvider{Key: key, KeyID: f.apnsKeyID, TeamID: f.apnsTeamID, Topic: f.apnsTopic}
		if f.apnsSandbox {
			p.Endpoint = messaging.APNsSandbox
		}
		out[messaging.APNs] = p
	}
	return out, nil
}
