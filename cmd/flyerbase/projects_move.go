package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/statebackup"
)

// boardEnv is the environment beside an app that has its board (docs/projects.md).
const boardEnv = "board"

// export writes an environment, and the project's board, to a file that only its owner can read.
func (p *projects) export(ctx context.Context, m *environments.Mover, project, env, to string) error {
	if to == "" {
		to = project + "-" + env + ".tar"
	}
	var with []string
	var board v1alpha1.Environment
	err := m.Get(ctx, client.ObjectKey{Name: project + "-" + boardEnv}, &board)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if err == nil && env != boardEnv && board.Spec.App != nil {
		with = append(with, board.Name)
	}
	f, err := os.OpenFile(to+".part", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the caller's own path
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(to + ".part") }()
	if err := errors.Join(m.Export(ctx, project+"-"+env, f, with...), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(to+".part", to); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "wrote %s. It has all data, accounts and the key that signs people in: keep it like a password\n", to)
	return nil
}

func (p *projects) importFile(ctx context.Context, m *environments.Mover, from, codeDir string) error {
	f, err := os.Open(from) //nolint:gosec // the caller's own path
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	file, err := statebackup.OpenFile(f, info.Size())
	if err != nil {
		return err
	}
	if code := file.Code(); code != nil {
		if codeDir == "" {
			codeDir = file.App.Project
		}
		if _, err := os.Lstat(codeDir); err == nil {
			_, _ = fmt.Fprintf(p.out, "%s is there already, so the code in the file stays there (-code DIR puts it elsewhere)\n", codeDir)
		} else if err := unpackCode(ctx, code, codeDir); err != nil {
			return fmt.Errorf("the code: %w", err)
		} else {
			_, _ = fmt.Fprintf(p.out, "the code is in %s, a Git repository with its history\n", codeDir)
		}
	}
	env, err := m.Import(ctx, file)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "%s runs, with its data as of %s. At a new address people sign in once more\n", env.Name, file.App.Time.Format("2 January 2006 15:04 MST"))
	return nil
}

// unpackCode makes a repository at dir from a bundle, with the bundle's branches.
func unpackCode(ctx context.Context, bundle io.Reader, dir string) error {
	tmp, err := os.CreateTemp("", "flyerbase-*.bundle")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = io.Copy(tmp, bundle)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	git := func(args ...string) error {
		out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput() //nolint:gosec // the caller's own path
		if err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
		return nil
	}
	// Into its place only once it is whole, so that a second try starts anew.
	part := dir + ".part"
	if err := os.RemoveAll(part); err != nil {
		return err
	}
	if err := git("clone", "--quiet", "--branch", "main", "--", tmp.Name(), part); err != nil {
		return err
	}
	// Its branches are the only copy now, so they can't stay those of a remote.
	if err := git("-C", part, "fetch", "--quiet", "--update-head-ok", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
		return err
	}
	if err := git("-C", part, "remote", "remove", "origin"); err != nil {
		return err
	}
	return os.Rename(part, dir)
}

// forwardNATS makes the cluster's NATS reachable from here until ctx ends.
func forwardNATS(ctx context.Context, cfg *rest.Config, c client.Client, namespace string) (string, error) {
	port, err := forwardRunning(ctx, cfg, c, namespace, client.MatchingLabels{"app.kubernetes.io/name": "nats", "app.kubernetes.io/component": "nats"}, 4222)
	if errors.Is(err, errNoPod) {
		return "", fmt.Errorf("no NATS pod runs in namespace %s (-nats-namespace)", namespace)
	} else if err != nil {
		return "", fmt.Errorf("port-forward to NATS: %w", err)
	}
	return fmt.Sprintf("nats://127.0.0.1:%d", port), nil
}

var errNoPod = errors.New("no pod runs")

// forwardRunning makes the port of a running pod with these labels reachable from here
// until ctx ends. When the pod goes, another one takes its place at the same address.
func forwardRunning(ctx context.Context, cfg *rest.Config, c client.Client, namespace string, labels client.MatchingLabels, port int) (uint16, error) {
	start := func(local uint16) (uint16, <-chan struct{}, error) {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(namespace), labels); err != nil {
			return 0, nil, err
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
				return forwardPodAt(ctx, cfg, namespace, pod.Name, local, port)
			}
		}
		return 0, nil, errNoPod
	}
	local, ended, err := start(0)
	if err != nil {
		return 0, err
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ended:
			}
			for {
				if _, ended, err = start(local); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
	}()
	return local, nil
}

// forwardPod makes a pod's port reachable from here until ctx ends, at the port it gives.
func forwardPod(ctx context.Context, cfg *rest.Config, namespace, pod string, port int) (uint16, error) {
	local, _, err := forwardPodAt(ctx, cfg, namespace, pod, 0, port)
	return local, err
}

// forwardPodAt is forwardPod with a local port, or 0 for any. The channel closes once
// the connection to the pod is lost.
func forwardPodAt(ctx context.Context, cfg *rest.Config, namespace, pod string, at uint16, port int) (local uint16, ended <-chan struct{}, err error) {
	set, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return 0, nil, err
	}
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return 0, nil, err
	}
	url := set.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("portforward").URL()
	ready, failed := make(chan struct{}), make(chan error, 1)
	fw, err := portforward.NewOnAddresses(spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url),
		[]string{"127.0.0.1"}, []string{fmt.Sprintf("%d:%d", at, port)}, ctx.Done(), ready, io.Discard, io.Discard)
	if err != nil {
		return 0, nil, err
	}
	lost := make(chan struct{})
	go func() {
		defer close(lost)
		failed <- fw.ForwardPorts()
	}()
	select {
	case <-ready:
	case err := <-failed:
		return 0, nil, err
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
	ports, err := fw.GetPorts()
	if err != nil {
		return 0, nil, err
	}
	return ports[0].Local, lost, nil
}
