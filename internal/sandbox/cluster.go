package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Cluster says where a command claims its sandbox pods.
type Cluster struct {
	// Kubeconfig is a kubeconfig file: the in-cluster config if empty.
	Kubeconfig string
	// Namespace is the warm pool's and its claims': this pod's if empty.
	Namespace string
	// WarmPool, Port and ReadyTimeout are as in Claims.
	WarmPool     string
	Port         int
	ReadyTimeout time.Duration
}

// ErrNoNamespace means nobody named the warm pool's namespace, and this
// isn't a pod, which would be in one.
var ErrNoNamespace = errors.New("not running in a pod, so name the namespace")

// namespaceFile holds a pod's namespace. Tests change it.
var namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// Connect says how to reach the cluster, and in which namespace.
func (c Cluster) Connect() (cfg *rest.Config, namespace string, err error) {
	if c.Kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", c.Kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, "", fmt.Errorf("kubernetes config: %w", err)
	}
	if c.Namespace != "" {
		return cfg, c.Namespace, nil
	}
	b, err := os.ReadFile(namespaceFile)
	if err != nil {
		return nil, "", ErrNoNamespace
	}
	return cfg, strings.TrimSpace(string(b)), nil
}

// Claims connects to the cluster and returns the claims of the warm pool.
func (c Cluster) Claims() (*Claims, error) {
	cfg, ns, err := c.Connect()
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Claims{Client: dyn, Namespace: ns, WarmPool: c.WarmPool, Port: c.Port, ReadyTimeout: c.ReadyTimeout}, nil
}
