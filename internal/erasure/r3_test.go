package erasure

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// cluster starts three JetStream servers in one cluster and returns their
// store directories and a client URL.
func cluster(t *testing.T) ([]string, string) {
	t.Helper()
	ports := []int{freePort(t), freePort(t), freePort(t)}
	var routes []string
	for _, p := range ports {
		routes = append(routes, fmt.Sprintf("nats-route://127.0.0.1:%d", p))
	}
	var dirs []string
	var url string
	var servers []*server.Server
	for i, p := range ports {
		dir := t.TempDir()
		opts := &server.Options{
			ServerName: fmt.Sprintf("n%d", i), Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: dir,
			Cluster: server.ClusterOpts{Name: "spike", Host: "127.0.0.1", Port: p},
			Routes:  server.RoutesFromStr(fmt.Sprintf("%s,%s,%s", routes[0], routes[1], routes[2])),
			NoSigs:  true,
		}
		s, err := server.NewServer(opts)
		if err != nil {
			t.Fatal(err)
		}
		go s.Start()
		t.Cleanup(s.Shutdown)
		dirs = append(dirs, dir)
		servers = append(servers, s)
		if !s.ReadyForConnections(10 * time.Second) {
			t.Fatal("server not ready")
		}
		if url == "" {
			url = s.ClientURL()
		}
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		ready := 0
		for _, srv := range servers {
			if srv.JetStreamIsClustered() && srv.JetStreamIsCurrent() {
				ready++
			}
		}
		if ready == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("JetStream cluster not ready (%d of 3)", ready)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return dirs, url
}

// holds reports which files under dir contain marker.
func holds(t *testing.T, dir string, marker []byte) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err == nil && bytes.Contains(b, marker) {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	return out
}

// TestSecureDeleteOnR3 is the #297 spike: SecureDeleteMsg on an R3 stream
// must overwrite the message in every replica's message blocks. It also
// reports where else (the Raft log) the bytes stay, and for how long.
func TestSecureDeleteOnR3(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-server cluster")
	}
	dirs, url := cluster(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var s jetstream.Stream
	for deadline := time.Now().Add(20 * time.Second); ; {
		s, err = js.CreateStream(ctx, jetstream.StreamConfig{Name: "SPIKE", Subjects: []string{"spike.>"}, Replicas: 3, Storage: jetstream.FileStorage})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("PERSONAL-ann@example.com-7Kq2")
	ack, err := js.Publish(ctx, "spike.users.u1", marker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, "spike.users.u1", []byte("later")); err != nil {
		t.Fatal(err)
	}
	// Every replica has written it.
	for deadline := time.Now().Add(10 * time.Second); ; {
		n := 0
		for _, d := range dirs {
			if len(holds(t, d, marker)) > 0 {
				n++
			}
		}
		if n == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("marker on %d of 3 replicas before delete", n)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := s.SecureDeleteMsg(ctx, ack.Sequence); err != nil {
		t.Fatal(err)
	}
	// The message blocks of every replica lose it; report anything else.
	for deadline := time.Now().Add(10 * time.Second); ; {
		left := map[int][]string{}
		for i, d := range dirs {
			for _, f := range holds(t, d, marker) {
				if filepath.Ext(f) == ".blk" && !bytesInRaft(f) {
					left[i] = append(left[i], f)
				}
			}
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("message blocks still hold the deleted message: %v", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
	deleted := time.Now()
	for i, d := range dirs {
		if f := holds(t, d, marker); len(f) > 0 {
			t.Logf("replica n%d still holds the bytes in the stream's Raft log: %v", i, f)
		}
	}
	// FLYERBASE_SPIKE_RAFT=1 waits for the Raft snapshot that compacts the
	// log (every 2 to 3 minutes in nats-server 2.15) and reports how long
	// the bytes stayed.
	if os.Getenv("FLYERBASE_SPIKE_RAFT") == "" {
		return
	}
	for deadline := time.Now().Add(5 * time.Minute); ; {
		n := 0
		for _, d := range dirs {
			if len(holds(t, d, marker)) > 0 {
				n++
			}
		}
		if n == 0 {
			t.Logf("the Raft logs of all replicas dropped the bytes %v after the delete", time.Since(deleted).Round(time.Second))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d replicas still hold the bytes 5 minutes after the delete", n)
		}
		time.Sleep(time.Second)
	}
}

// bytesInRaft is true for files of the stream's Raft group (its WAL),
// which hold proposals rather than the stream's own messages.
func bytesInRaft(rel string) bool {
	for d := filepath.Dir(rel); d != "." && d != "/"; d = filepath.Dir(d) {
		if filepath.Base(d) == "_js_" || filepath.Base(d) == "raft" {
			return true
		}
	}
	return false
}
