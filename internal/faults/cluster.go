// Package faults injects failures into the services Flyerbase depends on, so
// tests can check that its data guarantees hold while parts of the system
// fail: an in-process JetStream cluster whose nodes can be killed, restarted
// and made to step down, a TCP proxy that cuts connections and swallows
// replies, and a linearizability checker over recorded histories (see
// docs/consistency.md).
package faults

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
)

// Cluster is a JetStream cluster of in-process nats-server nodes. Each node
// keeps its ports and store directory across restarts, as a pod with a
// persistent volume would.
type Cluster struct {
	t     testing.TB
	name  string
	mu    sync.Mutex
	nodes []*node
}

type node struct {
	name                    string
	clientPort, clusterPort int
	dir                     string
	srv                     *server.Server // nil while the node is down
}

// NewCluster starts an n-node cluster and waits until JetStream has a meta
// leader. The cluster is shut down when the test ends.
func NewCluster(t testing.TB, n int) *Cluster {
	t.Helper()
	c := &Cluster{t: t}
	for i := range n {
		c.nodes = append(c.nodes, &node{
			name: fmt.Sprintf("n%d", i), clientPort: freePort(t), clusterPort: freePort(t), dir: t.TempDir(),
		})
	}
	// Another test process may have picked one of these ports too. Clusters of
	// different names refuse each other's nodes; two of one name would join.
	c.name = fmt.Sprintf("faults-%d-%d", os.Getpid(), c.nodes[0].clusterPort)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); c.Restart(i) }()
	}
	wg.Wait()
	t.Cleanup(func() {
		for i := range c.nodes {
			c.Kill(i)
		}
	})
	c.WaitReady(30 * time.Second)
	return c
}

// portsUsed holds the ports freePort handed out in this process.
var (
	portsMu   sync.Mutex
	portsUsed = map[int]bool{}
)

// firstPort and lastPort are where the nodes' ports come from: below what the
// kernel hands out for port 0 and for the local ends of connections, which is
// from 32768 on in Linux and from 16000 on in gVisor, where the checker of
// shared problems runs tests.
const firstPort, lastPort = 10000, 15999

// freePort finds a free port for a node. A node keeps its ports while it is
// down, and one that the kernel gave to some other connection meanwhile
// couldn't be listened on again: not while that lives, nor for a minute after.
//
// Ports are never handed out twice in one process: a free port stays free
// until its node listens on it, so two picks could otherwise return the
// same one, and the node that comes second never becomes ready.
func freePort(t testing.TB) int {
	t.Helper()
	portsMu.Lock()
	defer portsMu.Unlock()
	for range 200 {
		port := firstPort + rand.IntN(lastPort-firstPort+1)
		if portsUsed[port] {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = l.Close()
			portsUsed[port] = true
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

func (c *Cluster) options(n *node) *server.Options {
	var routes []string
	for _, o := range c.nodes {
		if o != n {
			routes = append(routes, fmt.Sprintf("nats://127.0.0.1:%d", o.clusterPort))
		}
	}
	o := &server.Options{
		ServerName: n.name, Host: "127.0.0.1", Port: n.clientPort,
		JetStream: true, MaxPayload: 8 << 20, StoreDir: n.dir, NoLog: true, NoSigs: true,
	}
	if len(c.nodes) == 1 {
		return o
	}
	o.Cluster = server.ClusterOpts{
		Name: c.name, Host: "127.0.0.1", Port: n.clusterPort, NoAdvertise: true,
		ConnectRetries: 120,
	}
	o.Routes = server.RoutesFromStr(strings.Join(routes, ","))
	return o
}

// Size is the number of nodes.
func (c *Cluster) Size() int { return len(c.nodes) }

// Addr is node i's client address (host:port); it does not change across
// restarts.
func (c *Cluster) Addr(i int) string { return fmt.Sprintf("127.0.0.1:%d", c.nodes[i].clientPort) }

// Dir is node i's store directory; it does not change across restarts.
func (c *Cluster) Dir(i int) string { return c.nodes[i].dir }

// URLs is a client URL list of every node, for connections that bypass any
// proxy (setup and final checks).
func (c *Cluster) URLs() string {
	var urls []string
	for i := range c.nodes {
		urls = append(urls, "nats://"+c.Addr(i))
	}
	return strings.Join(urls, ",")
}

// Name is node i's server name, as stream cluster info reports it.
func (c *Cluster) Name(i int) string { return c.nodes[i].name }

// Index returns the node with the given server name, or -1.
func (c *Cluster) Index(name string) int {
	for i, n := range c.nodes {
		if n.name == name {
			return i
		}
	}
	return -1
}

// Up reports whether node i is running.
func (c *Cluster) Up(i int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[i].srv != nil
}

// Kill shuts node i down. Its store stays on disk for Restart. Shutdown is
// orderly (the process does not lose unsynced writes the way a power cut
// would); what clients see is the same as a crashed pod: connections drop
// and the node stops voting.
func (c *Cluster) Kill(i int) {
	c.mu.Lock()
	s := c.nodes[i].srv
	c.nodes[i].srv = nil
	c.mu.Unlock()
	if s != nil {
		s.Shutdown()
		s.WaitForShutdown()
	}
}

// Restart starts node i again (or for the first time) on the same ports and
// store directory. It does nothing if the node is up.
func (c *Cluster) Restart(i int) {
	c.t.Helper()
	c.mu.Lock()
	n := c.nodes[i]
	if n.srv != nil {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	// A server that cannot listen (its port briefly taken) never becomes
	// ready, and a loaded machine can take a while to recover the store:
	// try again with a fresh server until the deadline.
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		s, err := server.NewServer(c.options(n))
		if err != nil {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go s.Start()
		if s.ReadyForConnections(10 * time.Second) {
			c.mu.Lock()
			n.srv = s
			c.mu.Unlock()
			return
		}
		s.Shutdown()
		s.WaitForShutdown()
		lastErr = fmt.Errorf("not ready (client port %d: %s, cluster port %d: %s)",
			n.clientPort, portState(n.clientPort), n.clusterPort, portState(n.clusterPort))
	}
	c.t.Errorf("restart %s: %v", n.name, lastErr)
}

// portState says whether something else holds port, for a failure message.
func portState(port int) string {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return "in use"
	}
	_ = l.Close()
	return "free"
}

// RestartAll starts every node that is down.
func (c *Cluster) RestartAll() {
	for i := range c.nodes {
		c.Restart(i)
	}
}

// Connect opens a client connection straight to the cluster (no proxy) and
// closes it when the test ends. It is for setup and final checks, so a request
// without a deadline waits as long for its answer as the cluster may take on a
// busy machine: the client's own limit is 5 seconds. What it sets up is asked for again
// if the answer got lost, as by a service.
func (c *Cluster) Connect(t testing.TB) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	opt := jetstream.WithDefaultTimeout(30 * time.Second)
	nc, _ := connect(t, c.URLs(), opt)
	js, err := natsconn.JetStream(nc, opt)
	if err != nil {
		t.Fatal(err)
	}
	return nc, js
}

func connect(t testing.TB, urls string, opts ...jetstream.JetStreamOpt) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	nc, err := nats.Connect(urls,
		nats.MaxReconnects(-1), nats.ReconnectWait(25*time.Millisecond),
		nats.ReconnectJitter(10*time.Millisecond, 10*time.Millisecond),
		nats.PingInterval(time.Second), nats.MaxPingsOutstanding(2),
		nats.IgnoreDiscoveredServers(), nats.RetryOnFailedConnect(true),
		nats.Timeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return nc, js
}

// WaitReady waits until JetStream answers account info requests, which needs
// a meta leader, and the meta leader sees every node, so a stream can be
// placed on all of them.
func (c *Cluster) WaitReady(timeout time.Duration) {
	c.t.Helper()
	_, js := c.Connect(c.t)
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := js.AccountInfo(ctx)
		cancel()
		if err == nil && c.peersKnown() {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("jetstream not ready after %s: account info: %v; peers seen by each node: %v", timeout, err, c.peerCounts())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// peerCounts lists how many JetStream peers each running node sees, for a
// failure message.
func (c *Cluster) peerCounts() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := map[string]int{}
	for _, n := range c.nodes {
		if n.srv != nil {
			counts[n.name] = len(n.srv.JetStreamClusterPeers())
		}
	}
	return counts
}

func (c *Cluster) peersKnown() bool {
	if len(c.nodes) == 1 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Only the meta leader answers; it must see every node with current
	// stats.
	for _, n := range c.nodes {
		if n.srv != nil && len(n.srv.JetStreamClusterPeers()) == len(c.nodes) {
			return true
		}
	}
	return false
}

// StreamLeader returns the node leading stream, or -1 if it has none (or
// the request failed, as it does during an election).
func (c *Cluster) StreamLeader(ctx context.Context, js jetstream.JetStream, stream string) int {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return -1
	}
	info := s.CachedInfo()
	if info.Cluster == nil {
		return -1
	}
	return c.Index(info.Cluster.Leader)
}

// WaitHealthy waits until stream has a leader, every node has a current
// replica of it, and a client of any node gets an answer when it reads from
// the stream.
func (c *Cluster) WaitHealthy(js jetstream.JetStream, stream string, timeout time.Duration) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := c.unhealthy(js, stream)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("stream %s not healthy after %s: %v", stream, timeout, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// unhealthy says what WaitHealthy still waits for, nil when it is nothing.
func (c *Cluster) unhealthy(js jetstream.JetStream, stream string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return err
	}
	info := s.CachedInfo()
	if info.Cluster == nil || info.Cluster.Leader == "" {
		return errors.New("it has no leader")
	}
	if n := len(info.Cluster.Replicas) + 1; n != len(c.nodes) {
		return fmt.Errorf("%d of %d nodes have a replica", n, len(c.nodes))
	}
	for _, r := range info.Cluster.Replicas {
		if !r.Current || r.Offline {
			return fmt.Errorf("the replica on %s: current %t, offline %t", r.Name, r.Current, r.Offline)
		}
	}
	if !info.Config.AllowDirect {
		return nil
	}
	return c.unanswered(stream)
}

// unanswered names a node whose clients get no answer when they read from
// stream, nil when there is none. A stream reports a leader and current
// replicas a moment before anyone answers reads of it. For the first two
// seconds only its leader does, so until then a node that lacks the
// connection to the leader's node refuses reads with "no responders".
func (c *Cluster) unanswered(stream string) error {
	for i, n := range c.nodes {
		nc, err := nats.Connect("nats://"+c.Addr(i), nats.Timeout(time.Second))
		if err != nil {
			return fmt.Errorf("%s: %w", n.name, err)
		}
		// Any subject will do: that it has no message is an answer too.
		_, err = nc.Request(jetstream.DefaultAPIPrefix+"DIRECT.GET."+stream+".any", nil, time.Second)
		nc.Close()
		if err != nil {
			return fmt.Errorf("a read at %s: %w", n.name, err)
		}
	}
	return nil
}

// StepDown asks stream's leader to hand over to another replica.
func StepDown(nc *nats.Conn, stream string) error {
	_, err := nc.Request(jetstream.DefaultAPIPrefix+"STREAM.LEADER.STEPDOWN."+stream, nil, 2*time.Second)
	return err
}

// Rand is a test's random source. Seed it from Seed so a failing run can
// be replayed.
func Rand(t testing.TB) *rand.Rand {
	t.Helper()
	return seeded(Seed(t))
}

func seeded(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// EachSeed runs a fault test once per seed, each as a subtest named
// seed=N, with a random source seeded from it and how long its workload
// runs (def, or FLYERBASE_FAULTS_DURATION).
//
// The seeds are fixed, so an unrelated change does not fail on a new
// interleaving: fixed lists the ones that have found a bug, and a test
// adds a few more of its own. FLYERBASE_FAULTS_RANDOM=n adds n seeds from
// the clock (CI does that when the data path changes, and the nightly run
// with many), and FLYERBASE_FAULTS_SEED=n runs only seed n, to replay one.
func EachSeed(t *testing.T, fixed []uint64, def time.Duration, run func(t *testing.T, rng *rand.Rand, dur time.Duration)) {
	t.Helper()
	dur := Duration(t, def)
	seeds := fixed
	if s := os.Getenv("FLYERBASE_FAULTS_SEED"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("FLYERBASE_FAULTS_SEED: %v", err)
		}
		seeds = []uint64{v}
	} else if s := os.Getenv("FLYERBASE_FAULTS_RANDOM"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			t.Fatalf("FLYERBASE_FAULTS_RANDOM: %v", err)
		}
		seeds = append([]uint64(nil), fixed...)
		for i := range n {
			seeds = append(seeds, uint64(time.Now().UnixNano())+uint64(i))
		}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Logf("FLYERBASE_FAULTS_SEED=%d", seed)
			run(t, seeded(seed), dur)
		})
	}
}
