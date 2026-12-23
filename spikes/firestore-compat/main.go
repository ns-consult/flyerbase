// Command firestore-compat is a spike: a Firestore-compatible endpoint in
// front of Flyerbase, so that unchanged Firebase SDKs can read, write, query
// and listen. It speaks google.firestore.v1.Firestore over gRPC (Admin SDKs,
// mobile SDKs, the JS SDK in Node) and the REST mapping of the same API
// (firebase/firestore/lite), and calls the Flyerbase Data API and realtime
// gateway over HTTP. Point an SDK at it as at the Firestore emulator.
package main

import (
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8091", "gRPC listen address")
	restAddr := flag.String("rest", "127.0.0.1:8092", "REST listen address (empty: off)")
	fbURL := flag.String("flyerbase", "http://127.0.0.1:8090", "Flyerbase Data API and realtime base URL")
	flag.Parse()

	srv := newServer(&fbClient{base: *fbURL, http: &http.Client{}})
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	g := grpc.NewServer()
	pb.RegisterFirestoreServer(g, srv)
	if *restAddr != "" {
		go func() {
			slog.Info("REST", "addr", *restAddr)
			if err := http.ListenAndServe(*restAddr, restHandler(srv)); err != nil {
				slog.Error("rest", "err", err)
				os.Exit(1)
			}
		}()
	}
	slog.Info("firestore-compat", "grpc", *addr, "flyerbase", *fbURL)
	if err := g.Serve(lis); err != nil {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
}
