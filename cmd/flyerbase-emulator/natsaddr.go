package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats-server/v2/server"
)

// logAddress is where the log's NATS server can be reached.
type logAddress struct {
	net.Listener
	host string // as -nats has it
}

// listenNATS takes the address that -nats names, or a free port without one.
// Nothing in the emulator asks who somebody is, so it has to be an address that
// no other computer can reach.
func listenNATS(addr string) (*logAddress, error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	colon := strings.LastIndexByte(addr, ':')
	if colon < 0 {
		return nil, fmt.Errorf("-nats %q has no port: want an address such as 127.0.0.1:4222", addr)
	}
	host := addr[:colon]
	if host != "127.0.0.1" && host != "localhost" && host != "[::1]" {
		return nil, fmt.Errorf("-nats %q: the host has to be 127.0.0.1, localhost or [::1], since anybody who reaches the log can read and change it", addr)
	}
	port, err := strconv.ParseUint(addr[colon+1:], 10, 16)
	if err != nil {
		return nil, fmt.Errorf("-nats %q: the port has to be a number from 0 to 65535", addr)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, fmt.Errorf("-nats %s is in use by another program: %w", addr, err)
	}
	if err != nil {
		return nil, fmt.Errorf("-nats %s: %w", addr, err)
	}
	// What localhost is stands in a file of the computer.
	if at, ok := ln.Addr().(*net.TCPAddr); !ok || !at.IP.IsLoopback() {
		_ = ln.Close()
		return nil, fmt.Errorf("-nats %s: %s is an address that others can reach", addr, ln.Addr())
	}
	return &logAddress{Listener: ln, host: host}, nil
}

func (l *logAddress) port() int { return l.Addr().(*net.TCPAddr).Port }

// url is what clients of the log connect to.
func (l *logAddress) url() string { return fmt.Sprintf("nats://%s:%d", l.host, l.port()) }

// serve gives ns the connections until the listener is closed. The server doesn't
// listen itself: it would only do so once it has written its files, and between a look
// if the address is free and that, somebody else could take it.
func (l *logAddress) serve(ns *server.Server) {
	for {
		client, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Such as too many open files, which ends when one is closed.
			slog.Error("nats", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		inside, err := ns.InProcessConn()
		if err != nil {
			_ = client.Close()
			continue
		}
		go pass(inside, client)
		go pass(client, inside)
	}
}

// pass copies what from sends to to, and closes both at its end.
func pass(to, from net.Conn) {
	_, _ = io.Copy(to, from)
	_ = to.Close()
	_ = from.Close()
}
