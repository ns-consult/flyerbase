// Command flyerbase-firestore serves a Firestore-compatible endpoint in
// front of the Data API and realtime gateway, so that apps built on the
// Firebase SDKs only change the SDK's host setting (epic #327). gRPC and
// HTTP (REST and WebChannel) listen on separate ports.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"github.com/ns-consult/flyerbase/internal/firestoreapi"
)

func main() {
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
	emulator := flag.Bool("emulator", false, "accept the Firebase emulators' credentials (\"Bearer owner\" is an admin); local use only")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := firestoreapi.New(firestoreapi.Config{Flyerbase: *fb, Realtime: *rt, Emulator: *emulator})
	g := grpc.NewServer()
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
	slog.Info("flyerbase-firestore", "grpc", *grpcAddr, "http", *httpAddr, "flyerbase", *fb, "realtime", *rt, "emulator", *emulator)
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
