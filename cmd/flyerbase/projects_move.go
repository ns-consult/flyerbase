package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/statebackup"
)

// export writes an environment to a file that only its owner can read.
func (p *projects) export(ctx context.Context, m *environments.Mover, project, env, to string) error {
	if to == "" {
		to = project + "-" + env + ".tar"
	}
	f, err := os.OpenFile(to+".part", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the caller's own path
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(to + ".part") }()
	if err := errors.Join(m.Export(ctx, project+"-"+env, f), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(to+".part", to); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "wrote %s. It has all data, accounts and the key that signs people in: keep it like a password\n", to)
	return nil
}

func (p *projects) importFile(ctx context.Context, m *environments.Mover, from string) error {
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
	env, err := m.Import(ctx, file)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "%s runs, with its data as of %s. At a new address people sign in once more\n", env.Name, file.App.Time.Format("2 January 2006 15:04 MST"))
	return nil
}

// forwardNATS makes the cluster's NATS reachable from here until ctx ends.
func forwardNATS(ctx context.Context, cfg *rest.Config, c client.Client, namespace string) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{"app.kubernetes.io/name": "nats", "app.kubernetes.io/component": "nats"}); err != nil {
		return "", err
	}
	name := ""
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning {
			name = pod.Name
		}
	}
	if name == "" {
		return "", fmt.Errorf("no NATS pod runs in namespace %s (-nats-namespace)", namespace)
	}
	port, err := forwardPod(ctx, cfg, namespace, name, 4222)
	if err != nil {
		return "", fmt.Errorf("port-forward to NATS: %w", err)
	}
	return fmt.Sprintf("nats://127.0.0.1:%d", port), nil
}

// forwardPod makes a pod's port reachable from here until ctx ends, at the port it gives.
func forwardPod(ctx context.Context, cfg *rest.Config, namespace, pod string, port int) (uint16, error) {
	set, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return 0, err
	}
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return 0, err
	}
	url := set.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("portforward").URL()
	ready, failed := make(chan struct{}), make(chan error, 1)
	fw, err := portforward.NewOnAddresses(spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url),
		[]string{"127.0.0.1"}, []string{fmt.Sprintf("0:%d", port)}, ctx.Done(), ready, io.Discard, io.Discard)
	if err != nil {
		return 0, err
	}
	go func() { failed <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		return 0, err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	ports, err := fw.GetPorts()
	if err != nil {
		return 0, err
	}
	return ports[0].Local, nil
}
