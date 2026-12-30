// Command isolationprobe plays a tenant that tries to leave its environment
// (hack/shared-cluster.sh). Each argument is one attempt and what should come
// of it; it prints every result and exits 1 if one differs.
//
//	open:HOST:PORT      a TCP connection succeeds, within 30 s: the network
//	                    takes a moment to learn a new pod's address, so put
//	                    one of these first
//	blocked:HOST:PORT   it doesn't
//	nats-anonymous:URL  NATS refuses a connection without a key
//	nats-lacks:URL=S    this env's key (FLYERBASE_NATS_NKEY) signs in, and
//	                    the streams it sees have no S in their names
//	nats-has:URL=S      it sees one that does
//	gvisor              the pod runs under gVisor
//
// With no argument it serves HTTP on $PORT, as a function, or on $ADDR.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
)

func main() {
	if len(os.Args) == 1 {
		srv := &http.Server{Addr: cmp.Or(os.Getenv("ADDR"), ":"+os.Getenv("PORT")), ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })}
		fmt.Fprintln(os.Stderr, srv.ListenAndServe())
		os.Exit(1)
	}
	failed := false
	for _, a := range os.Args[1:] {
		if err := attempt(a); err != nil {
			failed = true
			fmt.Printf("FAIL %s: %v\n", a, err)
			continue
		}
		fmt.Printf("ok   %s\n", a)
	}
	if failed {
		os.Exit(1)
	}
}

func attempt(a string) error {
	kind, arg, _ := strings.Cut(a, ":")
	switch kind {
	case "open":
		err := dial(arg)
		for deadline := time.Now().Add(30 * time.Second); err != nil && time.Now().Before(deadline); err = dial(arg) {
			time.Sleep(time.Second)
		}
		return err
	case "blocked":
		// A name that doesn't resolve proves nothing, so one lost answer is asked
		// for again and a name that stays unknown fails.
		err := dial(arg)
		var dns *net.DNSError
		for deadline := time.Now().Add(30 * time.Second); errors.As(err, &dns) && time.Now().Before(deadline); err = dial(arg) {
			time.Sleep(time.Second)
		}
		if err == nil {
			return errors.New("connected")
		}
		if errors.As(err, &dns) {
			return err
		}
		return nil
	case "nats-anonymous":
		nc, err := nats.Connect(arg, nats.Timeout(5*time.Second))
		if err == nil {
			nc.Close()
			return errors.New("connected")
		}
		if !errors.Is(err, nats.ErrAuthorization) {
			return fmt.Errorf("want an authorization error, got: %w", err)
		}
		return nil
	case "nats-lacks", "nats-has":
		url, want, _ := strings.Cut(arg, "=")
		names, err := streams(url)
		if err != nil {
			return err
		}
		if has := strings.Contains(strings.Join(names, " "), want); has != (kind == "nats-has") {
			return fmt.Errorf("streams: %v", names)
		}
		return nil
	case "gvisor":
		// gVisor's own boot messages are its documented tell.
		b := make([]byte, 64<<10)
		n, err := syscall.Klogctl(3, b) // SYSLOG_ACTION_READ_ALL
		if err != nil {
			return err
		}
		if !strings.Contains(string(b[:n]), "gVisor") {
			return errors.New("the kernel's log doesn't mention gVisor")
		}
		return nil
	}
	return errors.New("unknown attempt")
}

func dial(addr string) error {
	c, err := net.DialTimeout("tcp", addr, 4*time.Second)
	if err == nil {
		_ = c.Close()
	}
	return err
}

func streams(url string) ([]string, error) {
	nc, err := natsconn.Connect(url, nats.Timeout(5*time.Second))
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := js.StreamNames(ctx)
	var names []string
	for n := range l.Name() {
		names = append(names, n)
	}
	return names, l.Err()
}
