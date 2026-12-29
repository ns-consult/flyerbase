package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// natsAddressEnv makes the test's own binary the emulator.
const natsAddressEnv = "FLYERBASE_TEST_EMULATOR_MAIN"

func init() {
	if os.Getenv(natsAddressEnv) != "" {
		main()
		os.Exit(0)
	}
}

// natsAddressEmulator is an emulator that a test starts: the whole program, in folders of its own, with a stand-in for
// Postgres.
type natsAddressEmulator struct {
	t      *testing.T
	home   string // its user's folder
	temp   string // for its temporary files
	proxy  string // the only way out of the computer
	asked  *atomic.Int32
	lines  chan string // what it prints
	stderr bytes.Buffer
	cmd    *exec.Cmd
	ended  chan error // how it ended
}

func newNATSAddressEmulator(t *testing.T) *natsAddressEmulator {
	t.Helper()
	e := &natsAddressEmulator{t: t, home: t.TempDir(), temp: t.TempDir(), asked: new(atomic.Int32)}
	e.proxy = "http://" + natsAddressServe(t, "127.0.0.1", func(c net.Conn) {
		e.isAsked(c)
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	})
	return e
}

// isAsked counts whoever says something. Another test that looks whether a log is at this port says nothing.
func (e *natsAddressEmulator) isAsked(c net.Conn) {
	if n, _ := c.Read(make([]byte, 1)); n > 0 {
		e.asked.Add(1)
	}
}

// natsAddressServe is a server on this computer, for as long as the test runs.
func natsAddressServe(t *testing.T, host string, serve func(net.Conn)) (addr string) {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				serve(c)
			}()
		}
	}()
	return l.Addr().String()
}

// natsAddressSix says if this computer has the address ::1.
func natsAddressSix() bool {
	l, err := net.Listen("tcp", "[::1]:0")
	return err == nil && l.Close() == nil
}

// natsAddressOwn are this computer's addresses that others may reach.
func natsAddressOwn() (ips []string) {
	own, _ := net.InterfaceAddrs()
	for _, a := range own {
		if ip, ok := a.(*net.IPNet); ok && !ip.IP.IsLoopback() && !ip.IP.IsLinkLocalUnicast() {
			ips = append(ips, ip.IP.String())
		}
	}
	return ips
}

// natsAddressPostgres answers what the emulator asks its database while it starts: that it has the lock, that there is a
// generation, and else nothing.
func natsAddressPostgres(c net.Conn) {
	b := pgproto3.NewBackend(c, c)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{1, 2, 3, 4}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	sql := ""
	for b.Flush() == nil {
		m, err := b.Receive()
		if err != nil {
			return
		}
		count, lock := strings.Contains(sql, "count("), strings.Contains(sql, "advisory_lock(")
		switch m := m.(type) {
		case *pgproto3.Query:
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Parse:
			sql = m.Query
			b.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Describe:
			var params pgproto3.ParameterDescription
			for strings.Contains(sql, fmt.Sprintf("$%d", len(params.ParameterOIDs)+1)) {
				params.ParameterOIDs = append(params.ParameterOIDs, 25)
			}
			if m.ObjectType == 'S' {
				b.Send(&params)
			}
			column := pgproto3.FieldDescription{Name: []byte("x"), DataTypeOID: 16, DataTypeSize: -1, TypeModifier: -1}
			if count {
				column.DataTypeOID = 20
			}
			b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{column}})
		case *pgproto3.Bind:
			b.Send(&pgproto3.BindComplete{})
		case *pgproto3.Execute:
			switch {
			case count:
				b.Send(&pgproto3.DataRow{Values: [][]byte{{0, 0, 0, 0, 0, 0, 0, 1}}})
			case lock:
				b.Send(&pgproto3.DataRow{Values: [][]byte{{1}}})
			}
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		case *pgproto3.Sync:
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Terminate:
			return
		}
	}
}

// start starts it with a database that is there.
func (e *natsAddressEmulator) start(flags ...string) {
	e.t.Helper()
	e.run(append([]string{"-pg", "postgres://u@" + natsAddressServe(e.t, "127.0.0.1", natsAddressPostgres) + "/x?sslmode=disable"}, flags...)...)
}

// run starts it with these flags. Without -pg it has to download its database.
func (e *natsAddressEmulator) run(flags ...string) {
	e.t.Helper()
	args := []string{"-addr", "127.0.0.1:0", "-rules", "../../examples/quickstart/rules", "-types", "notes=Note"}
	e.stderr.Reset()
	e.cmd = exec.CommandContext(e.t.Context(), os.Args[0], append(args, flags...)...)
	e.cmd.Env = []string{natsAddressEnv + "=1", "GORACE=atexit_sleep_ms=0", "PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "TMPDIR=" + e.temp,
		"HTTP_PROXY=" + e.proxy, "HTTPS_PROXY=" + e.proxy, "http_proxy=" + e.proxy, "https_proxy=" + e.proxy}
	e.cmd.Stderr = &e.stderr
	r, w := io.Pipe()
	e.cmd.Stdout = w
	lines := make(chan string, 100)
	e.lines = lines
	go func() {
		defer close(lines)
		for s := bufio.NewScanner(r); s.Scan(); {
			lines <- s.Text()
		}
	}()
	if err := e.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	cmd, ended := e.cmd, make(chan error, 1)
	e.ended = ended
	go func() {
		ended <- cmd.Wait()
		_ = w.Close() // so that nobody waits for more lines
	}()
}

// ready waits for the three lines that it prints when it is ready: the URL, the log's address for a shell, and the project
// and environment. It gives the first two addresses.
func (e *natsAddressEmulator) ready(project, env string) (api, log string) {
	e.t.Helper()
	var got []string
	for late := time.After(60 * time.Second); len(got) < 3; {
		select {
		case line, ok := <-e.lines:
			if !ok {
				err := <-e.ended
				e.t.Fatalf("the emulator ended before it was ready: %v\nit printed %q\n%s", err, got, e.stderr.String())
			}
			got = append(got, line)
			late = time.After(15 * time.Second) // it is ready
		case <-late:
			_ = e.cmd.Process.Kill()
			err := <-e.ended
			e.t.Fatalf("the emulator prints only %q: %v\n%s", got, err, e.stderr.String())
		}
	}
	log, ok := strings.CutPrefix(got[1], "export FLYERBASE_NATS_URL=")
	if !regexp.MustCompile(`^http://127\.0\.0\.1:\d+$`).MatchString(got[0]) || !ok {
		e.t.Errorf("the emulator prints %q, want its URL and then export FLYERBASE_NATS_URL=...", got[:2])
	}
	if want := "flyerbase commands also take: -project " + project + " -env " + env; got[2] != want {
		e.t.Errorf("the emulator prints %q as its third line, want %q", got[2], want)
	}
	return got[0], log
}

// stop stops it as Ctrl+C does, and wants nothing left behind and nothing more printed.
func (e *natsAddressEmulator) stop() {
	e.t.Helper()
	_ = e.cmd.Process.Signal(os.Interrupt)
	if err := <-e.ended; err != nil {
		e.t.Errorf("the emulator ends with %v\n%s", err, e.stderr.String())
	}
	for line := range e.lines {
		e.t.Errorf("the emulator also prints %q", line)
	}
	e.nothingLeft()
}

func (e *natsAddressEmulator) nothingLeft() {
	e.t.Helper()
	for _, dir := range []string{e.temp, e.home} {
		if left := natsAddressFiles(e.t, dir); len(left) > 0 {
			e.t.Errorf("the emulator leaves %q behind", left)
		}
	}
}

func natsAddressFiles(t *testing.T, dir string) (files []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if path != dir {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// refused starts it with an address that it doesn't take, first without a database and then with one. It wants an error that
// names the flag or the address, before a database is looked for or asked, and before anything is written.
func (e *natsAddressEmulator) refused(addr string) {
	e.t.Helper()
	e.refusedWith(addr)
	e.refusedWith(addr, "-pg", "postgres://u@"+natsAddressServe(e.t, "127.0.0.1", e.isAsked)+"/x?sslmode=disable")
}

func (e *natsAddressEmulator) refusedWith(addr string, more ...string) {
	e.t.Helper()
	data := filepath.Join(e.t.TempDir(), "data") // not there yet
	kept := e.t.TempDir()
	if err := os.WriteFile(filepath.Join(kept, "mine"), []byte("x"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	flags := []string{"-nats", addr}
	if rand.IntN(2) == 0 {
		flags = []string{"-nats=" + addr}
	}
	if flags = append(flags, more...); rand.IntN(2) == 0 {
		flags = append(more, flags[:len(flags)-len(more)]...)
	}
	switch rand.IntN(3) {
	case 0:
		flags = append(flags, "-data", data)
	case 1:
		flags = append(flags, "-data", kept)
	}
	e.run(flags...)
	began := time.Now()
	timer := time.AfterFunc(30*time.Second, func() { _ = e.cmd.Process.Kill() })
	err := <-e.ended
	timer.Stop()
	said := e.stderr.String()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		e.t.Errorf("flyerbase-emulator %q: %v after %s, want an error\n%s", flags, err, time.Since(began), said)
	}
	for line := range e.lines {
		e.t.Errorf("flyerbase-emulator %q prints %q", flags, line)
	}
	if short := strings.TrimSpace(addr); !strings.Contains(said, "-nats") && (short == "" || !strings.Contains(said, short)) {
		e.t.Errorf("flyerbase-emulator %q says %q, which names neither -nats nor the address", flags, said)
	}
	if strings.Contains(said, "goroutine ") || e.asked.Load() > 0 {
		e.t.Errorf("flyerbase-emulator %q panics, or downloads something or asks the database first (%d requests)\n%s", flags, e.asked.Load(), said)
	}
	e.nothingLeft()
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("flyerbase-emulator %q makes the folder for -data: %v", flags, err)
	}
	if files := natsAddressFiles(e.t, kept); len(files) != 1 {
		e.t.Errorf("flyerbase-emulator %q leaves %q in the folder for -data", flags, files)
	}
}

// natsAddressFree is a port that nothing has. It isn't among those that the system gives out by itself, so that nothing else
// gets it in the meantime.
func natsAddressFree(t *testing.T, host string) string {
	t.Helper()
	for range 100 {
		port := strconv.Itoa(10_000 + rand.IntN(20_000))
		if l, err := net.Listen("tcp", net.JoinHostPort(host, port)); err == nil {
			_ = l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return ""
}

// usesLog wants the emulator's log at this address and nowhere else: a document written through the API is in it. It gives
// the number of the log's last message before that.
func (e *natsAddressEmulator) usesLog(api, addr, stream string) (before uint64) {
	e.t.Helper()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(addr, "nats://"))
	others := append(natsAddressOwn(), "127.0.0.2", "127.8.9.10") // all of 127.0.0.0/8 is this computer
	if strings.Contains(addr, "[::1]") {
		others = append(others, "127.0.0.1")
	}
	for _, ip := range others {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, port), 5*time.Second); err == nil {
			// Another test's server can have the same port at another address. A log speaks first.
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			hello := make([]byte, len("INFO "))
			_, _ = io.ReadFull(c, hello)
			_ = c.Close()
			if string(hello) != "INFO " {
				continue
			}
			e.t.Errorf("the log is to be at %s, and nowhere else: %s port %s answers too", addr, ip, port)
		}
	}
	nc, err := nats.Connect(addr)
	if err != nil {
		e.t.Errorf("the emulator's log isn't at %s: %v", addr, err)
		return 0
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), 20*time.Second)
	defer cancel()
	log, err := js.Stream(ctx, stream)
	if err != nil {
		e.t.Errorf("no stream %s at %s: %v", stream, addr, err)
		return 0
	}
	before = log.CachedInfo().State.LastSeq
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/v1/documents/notes/n%d", api, rand.Int64()), strings.NewReader(`{"owner": "alice", "text": "hello"}`))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer eyJzdWIiOiJhbGljZSJ9") // {"sub":"alice"}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Errorf("the emulator at %s: %v", api, err)
		return before
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	info, err := log.Info(ctx)
	if err != nil || res.StatusCode/100 != 2 || info.State.LastSeq <= before {
		e.t.Errorf("a document written at %s: %s %s, and the log at %s went from %d to %+v, %v", api, res.Status, body, addr, before, info, err)
	}
	return before
}

// With -nats the log is where one says, and the emulator prints that address.
func TestEmulatorNATSAddress(t *testing.T) {
	t.Parallel()
	for i, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			if host == "[::1]" && !natsAddressSix() {
				t.Skip("no IPv6 here")
			}
			e := newNATSAddressEmulator(t)
			project, env := fmt.Sprintf("p%d", rand.IntN(1e6)), fmt.Sprintf("e%d", rand.IntN(1e6))
			stream := "FB_" + strings.ToUpper(project+"_"+env) + "_DB_DEFAULT"
			port := natsAddressFree(t, strings.Trim(host, "[]"))
			flags := []string{"-nats", host + ":" + port, "-project", project, "-env", env}
			kept := t.TempDir()
			if i == 0 {
				flags = append(flags, "-data", kept)
			}
			for round := range 2 { // the address is free again once it has stopped
				if round == 1 && rand.IntN(2) == 0 {
					flags[0], flags[1] = "--nats="+flags[1], "-shards=1"
				}
				e.start(flags...)
				api, log := e.ready(project, env)
				if want := "nats://" + host + ":" + port; log != want {
					t.Errorf("the emulator prints the address %s for -nats %s:%s, want %s", log, host, port, want)
				}
				if before := e.usesLog(api, log, stream); i == 0 && round == 1 && before == 0 {
					t.Error("what was written before isn't in the log any more, with -data")
				}
				e.stop()
			}
			if files := natsAddressFiles(t, kept); i == 0 && len(files) == 0 {
				t.Error("nothing is kept with -data")
			}
		})
	}
}

// The same in this process, so that a report of what the tests run has it. It runs before the parallel tests go on.
func TestEmulatorNATSInProcess(t *testing.T) {
	if !regexp.MustCompile(`(?m)^  -nats `).Match(natsAddressHelp(t)) {
		t.Fatal("flyerbase-emulator has no flag -nats") // with which main would end this process
	}
	addr := "127.0.0.1:" + natsAddressFree(t, "127.0.0.1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	args, flags, stdout := os.Args, flag.CommandLine, os.Stdout
	t.Setenv("TMPDIR", t.TempDir())
	os.Args = []string{"flyerbase-emulator", "-addr", "127.0.0.1:0", "-rules", "../../examples/quickstart/rules", "-types", "notes=Note",
		"-pg", "postgres://u@" + natsAddressServe(t, "127.0.0.1", natsAddressPostgres) + "/x?sslmode=disable", "-nats", addr}
	flag.CommandLine, os.Stdout = flag.NewFlagSet(os.Args[0], flag.ExitOnError), w
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer func() { _ = w.Close() }()
		main() // an error ends the whole test
	}()
	var lines []string
	for s := bufio.NewScanner(r); s.Scan(); {
		if lines = append(lines, s.Text()); len(lines) == 3 {
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
		}
	}
	<-ended
	os.Args, flag.CommandLine, os.Stdout = args, flags, stdout
	if want := []string{"export FLYERBASE_NATS_URL=nats://" + addr, "flyerbase commands also take: -project demo -env emulator"}; len(lines) != 3 || !slices.Equal(lines[1:], want) {
		t.Errorf("the emulator prints %q, want its URL and %q", lines, want)
	}
}

// Without -nats, and with port 0, the log has a free port, and what the emulator prints has the port.
func TestEmulatorNATSFreePort(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	var running []*natsAddressEmulator
	hosts := []string{"127.0.0.1", "127.0.0.1", "127.0.0.1", "localhost"}
	starts := [][]string{nil, {"-nats", ""}, {"-nats", "127.0.0.1:0"}, {"-nats", "localhost:0"}}
	if natsAddressSix() {
		hosts, starts = append(hosts, "[::1]"), append(starts, []string{"-nats", "[::1]:0"})
	}
	for _, flags := range starts {
		e := newNATSAddressEmulator(t)
		e.start(flags...)
		running = append(running, e)
	}
	for i, e := range running { // all at once
		api, log := e.ready("demo", "emulator")
		if !regexp.MustCompile(`^nats://`+regexp.QuoteMeta(hosts[i])+`:[1-9]\d*$`).MatchString(log) || seen[log] {
			t.Errorf("the emulator prints the address %q, want nats://%s: and a free port", log, hosts[i])
		}
		seen[log] = true
		e.usesLog(api, log, "FB_DEMO_EMULATOR_DB_DEFAULT")
	}
	for _, e := range running {
		e.stop()
	}
}

// An address that is taken is said at once, and stays with whoever has it.
func TestEmulatorNATSTaken(t *testing.T) {
	t.Parallel()
	hosts := []string{"127.0.0.1"}
	if natsAddressSix() {
		hosts = append(hosts, "::1")
	}
	for _, host := range hosts {
		taken := natsAddressServe(t, host, func(c net.Conn) { _, _ = io.WriteString(c, "mine\n") })
		addrs := []string{taken, taken}
		if _, port, _ := net.SplitHostPort(taken); host == "127.0.0.1" {
			addrs = append(addrs, "localhost:"+port)
		}
		e := newNATSAddressEmulator(t)
		for _, addr := range addrs {
			e.refused(addr)
			if said := e.stderr.String(); !regexp.MustCompile(`(?i)in use|taken`).MatchString(said) {
				t.Errorf("flyerbase-emulator -nats %s doesn't say that the address is in use: %s", addr, said)
			}
		}
		c, err := net.Dial("tcp", taken)
		if err != nil {
			t.Fatal(err)
		}
		if line, _ := bufio.NewReader(c).ReadString('\n'); line != "mine\n" {
			t.Errorf("%q answers at the address that was taken", line)
		}
		_ = c.Close()
	}

	// Another emulator has it, and goes on.
	first, second := newNATSAddressEmulator(t), newNATSAddressEmulator(t)
	addr := "127.0.0.1:" + natsAddressFree(t, "127.0.0.1")
	first.start("-nats", addr)
	api, log := first.ready("demo", "emulator")
	second.refused(addr)
	first.usesLog(api, log, "FB_DEMO_EMULATOR_DB_DEFAULT")
	first.stop()
}

// Whoever reaches the log can read and write all of it, so no other computer may, and what is no address is none.
func TestEmulatorNATSRefuses(t *testing.T) {
	t.Parallel()
	port := natsAddressFree(t, "127.0.0.1")
	addrs := []string{"0.0.0.0:", ":", "[::]:", "192.168.1.20:", "10.0.0.7:", "example.com:", "169.254.1.1:", "[fe80::1]:", "*:", "127.0.0.1.example.com:", "localhost.example.com:", "[::ffff:10.0.0.7]:", "0:", "127.0.0.2:", "127.1.2.3:", "LOCALHOST.example:",
		"172.16.0.1:", "[fd00::1]:", "printer.local:", "LOCALHOST:", "Localhost:", " 127.0.0.1:", "127.1:", "[0:0:0:0:0:0:0:1]:", "[::ffff:127.0.0.1]:",
		fmt.Sprintf("host%d:", rand.IntN(1e6)), fmt.Sprintf("host%d.lan:", rand.IntN(1e6)), fmt.Sprintf("%d.%d.%d.%d:", 11+rand.IntN(100), rand.IntN(256), rand.IntN(256), 1+rand.IntN(250)),
		fmt.Sprintf("[2001:db8::%x]:", 1+rand.IntN(60_000))}
	for i := range addrs {
		addrs[i] += port
	}
	if host, err := os.Hostname(); err == nil && host != "" && host != "localhost" {
		addrs = append(addrs, host+":"+port)
	}
	for _, ip := range natsAddressOwn() {
		addrs = append(addrs, net.JoinHostPort(ip, port))
	}
	addrs = append(addrs, "127.0.0.1", "localhost", "[::1]", port, "127.0.0.1:", "127.0.0.1:x", "127.0.0.1:-1", "127.0.0.1:65536", "127.0.0.1:70000", "127.0.0.1:"+port+"x", "nats://127.0.0.1:"+port, "127.0.0.1:"+port+",127.0.0.1:0", " ", "0.0.0.0:0", ":0")
	addrs = slices.Compact(addrs)
	work := make(chan string)
	for i := range 4 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			e := newNATSAddressEmulator(t)
			for addr := range work {
				e.refused(addr)
			}
		})
	}
	go func() {
		defer close(work)
		for _, a := range addrs {
			work <- a
		}
	}()
}

// natsAddressHelp is what the emulator says with -h.
func natsAddressHelp(t *testing.T) []byte {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-h")
	cmd.Env = append(os.Environ(), natsAddressEnv+"=1")
	help, _ := cmd.CombinedOutput()
	return help
}

// The help says what the flag is for, and the quickstart shows how a command gets the log's address.
func TestEmulatorNATSDocs(t *testing.T) {
	help := string(natsAddressHelp(t))
	_, text, ok := strings.Cut(help, "\n  -nats ")
	text, _, _ = strings.Cut(text, "\n  -")
	if low := strings.ToLower(text); !ok || len(text) < 30 || !strings.Contains(low, "log") {
		t.Errorf("flyerbase-emulator -h doesn't say what -nats is for, in a few words with \"log\" among them: %q\n%s", text, help)
	}
	raw, err := os.ReadFile("../../docs/quickstart.md")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.ReplaceAll(string(raw), "\\\n", " ") // a command may go on in the next line
	for what, want := range map[string]string{
		"a command that starts the emulator with -nats 127.0.0.1:4222": `(?m)^[ $]*[^#\s].*flyerbase-emulator .*-nats[ =]127\.0\.0\.1:4222`,
		"the line with the log's address, as it is printed":            `(?m)^ *export FLYERBASE_NATS_URL=nats://127\.0\.0\.1:4222$`,
		"the line with the project, as it is printed":                  `(?m)^ *flyerbase commands also take: -project demo -env emulator$`,
	} {
		if !regexp.MustCompile(want).MatchString(docs) {
			t.Errorf("docs/quickstart.md doesn't have %s", what)
		}
	}
}

// TestEmulatorNATSDemo shows an emulator whose log is where one says, and a second one that finds the address taken.
func TestEmulatorNATSDemo(t *testing.T) {
	addr := "127.0.0.1:" + natsAddressFree(t, "127.0.0.1")
	first, second := newNATSAddressEmulator(t), newNATSAddressEmulator(t)
	fmt.Printf("$ flyerbase-emulator -rules rules -nats %s\n", addr)
	first.start("-nats", addr)
	api, log := first.ready("demo", "emulator")
	fmt.Printf("%s\nexport FLYERBASE_NATS_URL=%s\nflyerbase commands also take: -project demo -env emulator\n", api, log)
	if u, err := url.Parse(log); err != nil || u.Host != addr {
		t.Errorf("the log is at %s, want %s", log, addr)
	}
	first.usesLog(api, log, "FB_DEMO_EMULATOR_DB_DEFAULT")
	second.refused(addr)
	fmt.Printf("\nMeanwhile, in another terminal:\n$ flyerbase-emulator -rules rules -nats %s\n%s", addr, second.stderr.String())
	second.refused("0.0.0.0:4222")
	fmt.Printf("$ flyerbase-emulator -rules rules -nats 0.0.0.0:4222\n%s", second.stderr.String())
	first.stop()
}
