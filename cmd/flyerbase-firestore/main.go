// Command flyerbase-firestore serves a Firestore-compatible endpoint in
// front of the Data API and realtime gateway, so that apps built on the
// Firebase SDKs only change the SDK's host setting (epic #327). gRPC and
// HTTP (REST and WebChannel) listen on separate ports.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"

	"github.com/ns-consult/flyerbase/internal/firestoreapi"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	telemetry.Logs("flyerbase-firestore")
	if err := run(); err != nil {
		slog.Error("flyerbase-firestore", "err", err)
		os.Exit(1)
	}
}

func run() error {
	grpcAddr := flag.String("grpc", ":8091", "gRPC listen address")
	httpAddr := flag.String("http", ":8092", "REST and WebChannel listen address (empty: off)")
	fb := flag.String("flyerbase", "http://127.0.0.1:8090", "base URL of the Data API")
	rt := flag.String("realtime", "", "base URL of the realtime gateway (empty: the -flyerbase URL)")
	natsURL := flag.String("nats", "", "NATS URL for open transactions shared by every replica (empty: in memory, one replica only)")
	txnBucket := flag.String("txn-bucket", "FIRESTORE_TXNS", "NATS key-value bucket for open transactions")
	self := flag.String("self", "", "this replica's REST and WebChannel address as the others reach it, such as $(POD_IP):8092 (empty: one replica)")
	peers := flag.String("peers", "", "DNS name that resolves to every replica, such as a headless Service; WebChannel requests for another replica's session are forwarded there")
	database := flag.String("database", firestoreapi.DefaultDatabase, "Firestore database id the apps use; requests for any other are refused")
	emulator := flag.Bool("emulator", false, "accept the Firebase emulators' credentials (\"Bearer owner\" is an admin); local use only")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var txns firestoreapi.TxnStore
	if *natsURL != "" {
		nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
		if err != nil {
			return err
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		if txns, err = firestoreapi.NewNATSTxns(ctx, js, *txnBucket); err != nil {
			return err
		}
	}
	cfg := firestoreapi.Config{Flyerbase: *fb, Realtime: *rt, Emulator: *emulator, Database: *database, Txns: txns, Self: *self}
	if *peers != "" {
		if *self == "" {
			return errors.New("-peers needs -self")
		}
		_, port, err := net.SplitHostPort(*self)
		if err != nil {
			return fmt.Errorf("-self: %w", err)
		}
		cfg.Peers = firestoreapi.DNSPeers(*peers, port)
	}
	srv := firestoreapi.New(cfg)
	g := grpc.NewServer(firestoreapi.ServerOptions()...)
	srv.Register(g)
	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return err
	}
	errs := make(chan error, 2)
	go func() { errs <- g.Serve(lis) }()
	var hs *http.Server
	if *httpAddr != "" {
		hs = &http.Server{Addr: *httpAddr, Handler: srv.HTTPHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { errs <- hs.ListenAndServe() }()
	}
	slog.InfoContext(ctx, "flyerbase-firestore", "grpc", *grpcAddr, "http", *httpAddr, "flyerbase", *fb, "realtime", *rt, "emulator", *emulator, "shared transactions", *natsURL != "", "self", *self, "peers", *peers)
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	g.GracefulStop()
	if hs != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
