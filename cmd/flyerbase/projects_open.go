package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/internal/athome"
	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/repos"
)

const (
	frontName      = "flyerbase-front"
	frontNamespace = "flyerbase-system"
	// openPort stays the same from one time to the next, since tools have it in their files.
	openPort = 4519
)

// appCode is the folder with an app's code. What the console keeps is in its .git, which
// no tool sends anywhere.
type appCode struct{ project, dir string }

func (a appCode) kept(name string) string { return filepath.Join(a.dir, ".git", "flyerbase", name) }

func (a appCode) store() *repos.Store {
	return &repos.Store{Dir: filepath.Join(a.dir, ".git", "flyerbase")}
}

// secret is a key that is made once and kept.
func (a appCode) secret(name string) (string, error) {
	b, err := os.ReadFile(a.kept(name))
	if errors.Is(err, fs.ErrNotExist) {
		b = []byte(rand.Text())
		err = os.WriteFile(a.kept(name), b, 0o600)
	}
	return string(b), err
}

func openCode(project, dir string) (appCode, error) {
	dir, err := filepath.Abs(cmp.Or(dir, project))
	if err != nil {
		return appCode{}, err
	}
	a := appCode{project, dir}
	if _, err := os.Stat(filepath.Join(a.dir, ".git", "HEAD")); err != nil {
		return a, fmt.Errorf("no code of the app at %s: flyerbase projects import puts it there, and -code DIR says where else it is", a.dir)
	}
	return a, nil
}

// open serves the app's console on this computer until it is told to stop.
func (p *projects) open(ctx context.Context, cfg *rest.Config, m *environments.Mover, project, env, dir string, port int) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := openCode(project, dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(code.kept(""), 0o700); err != nil {
		return err
	}
	store := code.store()
	if _, err := store.Seed(ctx, project, code.dir); err != nil {
		return fmt.Errorf("the code in %s: %w", code.dir, err)
	}
	// With this, git pull flyerbase main in the folder gets what agents did since.
	if err := exec.CommandContext(ctx, "git", "-C", code.dir, "remote", "get-url", "flyerbase").Run(); err != nil { //nolint:gosec // the caller's own path
		if out, err := exec.CommandContext(ctx, "git", "-C", code.dir, "remote", "add", "flyerbase", code.kept(project+".git")).CombinedOutput(); err != nil { //nolint:gosec // as above
			return fmt.Errorf("git remote add: %w: %s", err, out)
		}
	}
	toolKey, err := code.secret("tool.key")
	if err != nil {
		return err
	}
	front, domain, err := p.front(ctx, cfg)
	if err != nil {
		return err
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("%w (-port N takes another one)", err)
	}
	defer func() { _ = l.Close() }()
	address := "http://" + l.Addr().String()
	if err := os.WriteFile(code.kept("address"), []byte(address), 0o600); err != nil {
		return err
	}
	joinWith := "flyerbase projects join " + project + " claude-code"
	if dir != "" {
		joinWith += " -code " + strconv.Quote(code.dir)
	}
	version := "unknown"
	if b, ok := debug.ReadBuildInfo(); ok {
		version = b.Main.Version
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	s := &athome.Server{Mover: m, Kube: kube, Project: project, Env: env, Front: front, Domain: domain, Repos: store, Key: rand.Text(), ToolKey: toolKey, Join: joinWith, Version: version}
	_, _ = fmt.Fprintln(p.out, "opening the board, and making the app's beta if there is none")
	if err := s.Open(ctx); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "%s is open at\n\n  %s/?key=%s\n\nThe address is for you alone. Agents join with: %s\nCtrl-C closes it\n", project, address, s.Key, joinWith)
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		// A version that is going online gets there first.
		last, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = srv.Shutdown(last)
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// front makes flyerbase-front reachable from here, and says which domain it serves.
func (p *projects) front(ctx context.Context, cfg *rest.Config) (*url.URL, string, error) {
	var cm corev1.ConfigMap
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: frontNamespace, Name: frontName}, &cm); err != nil {
		return nil, "", fmt.Errorf("the service that apps are reached through: %w", err)
	}
	port, err := forwardRunning(ctx, cfg, p.client, frontNamespace, client.MatchingLabels{"app": frontName}, 8080)
	if err != nil {
		return nil, "", fmt.Errorf("port-forward to %s in namespace %s: %w", frontName, frontNamespace, err)
	}
	return &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}, cm.Data["domain"], nil
}

// join makes a folder for one more tool. The console needn't be open for it.
func join(ctx context.Context, project, tool, dir, to string, out io.Writer) error {
	code, err := openCode(project, dir)
	if err != nil {
		return err
	}
	address, err := os.ReadFile(code.kept("address"))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("run this first, and leave it open: flyerbase projects open %s", project)
	} else if err != nil {
		return err
	}
	key, err := code.secret("tool.key")
	if err != nil {
		return err
	}
	to = cmp.Or(to, code.dir+"-"+tool)
	if err := athome.Join(ctx, code.store(), project, tool, strings.TrimSpace(string(address)), key, to); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "%s has the app's newest files. Open your tool there, and tell it to read GUIDE.md\n", to)
	return nil
}
