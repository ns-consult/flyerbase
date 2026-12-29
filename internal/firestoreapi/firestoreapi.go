// Package firestoreapi serves google.firestore.v1.Firestore over Flyerbase,
// so that unchanged Firebase SDKs can read, write, query and listen (epic
// #327). It speaks gRPC (Admin, Android, Apple and Node client SDKs), the
// REST mapping of the same API (firebase/firestore/lite and the browser
// SDK's one-shot calls) and WebChannel (the browser SDK's streams), and calls
// the Data API and realtime gateway over HTTP. It began as the spike in
// spikes/firestore-compat.
package firestoreapi

import (
	"net/http"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
)

// Config configures a Server.
type Config struct {
	// Flyerbase is the base URL of the Data API (/v1/documents, /v1/query,
	// /v1/batch).
	Flyerbase string
	// Realtime is the base URL of the realtime gateway (/v1/listen); empty
	// means Flyerbase, as in flyerbase-emulator.
	Realtime string
	// HTTP is the client for those calls; nil means http.DefaultClient.
	HTTP *http.Client
	// Emulator accepts the Firebase emulators' credentials. Never set it
	// on a server reachable from a network.
	Emulator bool
	// OwnerToken, with Emulator, is the token that "Bearer owner" is sent on
	// as; empty means an unsigned one of a user with the admin role.
	OwnerToken string
	// Database is the id of the Firestore database served, which requests
	// must name; empty means DefaultDatabase.
	Database string
	// Txns keeps open transactions; nil keeps them in memory, which only
	// works with one replica. Use NATSTxns behind a load balancer.
	Txns TxnStore
	// Self is this replica's REST and WebChannel address (host:port) as
	// the other replicas reach it, and Peers lists them all. With both
	// set, a WebChannel request that reaches the wrong replica is
	// forwarded to the one holding its session (peers.go). Empty means
	// one replica.
	Self  string
	Peers Peers
}

// Server is a Firestore-compatible endpoint.
type Server struct {
	s   *server
	cfg Config
}

// New returns a Server for cfg.
func New(cfg Config) *Server {
	hc := cfg.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	rt := cfg.Realtime
	if rt == "" {
		rt = cfg.Flyerbase
	}
	return &Server{s: newServer(&fbClient{base: cfg.Flyerbase, rt: rt, http: hc, emulator: cfg.Emulator, ownerToken: cfg.OwnerToken}, cfg.Database, cfg.Txns), cfg: cfg}
}

// Register adds the Firestore service to a gRPC server.
func (s *Server) Register(g *grpc.Server) { pb.RegisterFirestoreServer(g, s.s) }

// HTTPHandler serves the REST mapping and WebChannel streams.
func (s *Server) HTTPHandler() http.Handler { return restHandler(s.s, s.cfg.Self, s.cfg.Peers) }
