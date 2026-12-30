package pgconnect

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestASilentServerIsGivenUp(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	c, err := dial(t.Context(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	if err := raw.Control(func(fd uintptr) {
		for name, opt := range map[string]int{"user timeout": unix.TCP_USER_TIMEOUT, "idle": unix.TCP_KEEPIDLE, "interval": unix.TCP_KEEPINTVL, "count": unix.TCP_KEEPCNT} {
			got[name], _ = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, opt)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got["user timeout"] != 30_000 {
		t.Errorf("the kernel waits %d ms for an acknowledgement", got["user timeout"])
	}
	if idle := got["idle"] + got["interval"]*got["count"]; idle != 30 {
		t.Errorf("an idle connection is given up after %d s: %v", idle, got)
	}
}
