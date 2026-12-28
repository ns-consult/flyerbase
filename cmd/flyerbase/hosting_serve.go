package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/hosting"
)

// hostingServe serves dir at addr until somebody stops the program. name is
// the site's in a config with several.
func hostingServe(dir, configFile, name, addr string, stdout io.Writer) error {
	site, err := hosting.NewLocalSite(dir, configFile, name)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-addr: %w", err)
	}
	listeners, err := hostingListen(host, port)
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%w. Choose another one with -addr, such as localhost:5001", err)
	}
	if err != nil {
		return err
	}
	stopped, ignore := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer ignore()
	srv := &http.Server{Handler: site, ReadHeaderTimeout: 10 * time.Second}
	defer func() { _ = srv.Close() }()
	ended := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() { ended <- srv.Serve(l) }()
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "localhost" // it listens to every address, and this is one that a browser can open
	}
	_, port, _ = net.SplitHostPort(listeners[0].Addr().String())
	if _, err := fmt.Fprintf(stdout, "Serving %s at http://%s (Ctrl-C stops it)\n", dir, net.JoinHostPort(host, port)); err != nil {
		return err
	}
	if site.Ignored > 0 {
		_, _ = fmt.Fprintf(stdout, "left out by the config's ignore list: %d files\n", site.Ignored)
	}
	select {
	case err := <-ended:
		return err
	case <-stopped.Done():
		return nil
	}
}

// hostingListen listens on host and port. For localhost that is 127.0.0.1
// and ::1, since a browser may ask either of them, and another program may
// have the port on one of them.
func hostingListen(host, port string) ([]net.Listener, error) {
	if host != "localhost" {
		l, err := net.Listen("tcp", net.JoinHostPort(host, port))
		return []net.Listener{l}, err
	}
	for {
		four, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			return nil, err
		}
		_, same, _ := net.SplitHostPort(four.Addr().String())
		six, err := net.Listen("tcp", net.JoinHostPort("::1", same))
		if err == nil {
			return []net.Listener{four, six}, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return []net.Listener{four}, nil // this computer has no ::1
		}
		_ = four.Close()
		if port != "0" {
			return nil, err
		}
	}
}
