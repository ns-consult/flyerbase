// Command flyerbase-environments is the Environment controller, for clusters
// that several teams share: it makes each project environment's namespace,
// NATS account, network policies and quota. See docs/projects.md.
package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/pgconnect"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	metricsAddr := flag.String("metrics-addr", ":8080", "metrics address")
	probeAddr := flag.String("probe-addr", ":8081", "health probe address")
	leaderElect := flag.Bool("leader-elect", true, "elect a leader, so replicas can run side by side")
	natsNamespace := flag.String("nats-namespace", "nats", "namespace of NATS, for its accounts file and system key")
	natsURL := flag.String("nats-url", "nats://nats-headless.nats.svc.cluster.local:4222", "NATS URL whose name resolves to every server")
	natsServers := flag.Int64("nats-servers", 3, "NATS servers in the cluster")
	natsReplicas := flag.Int64("nats-replicas", 3, "replicas of each environment's streams")
	natsCapacity := resourceFlag("nats-capacity", "10Gi", "file storage of one NATS server; environments that don't fit are refused")
	functionRuntime := flag.String("function-runtime", "gvisor", "RuntimeClass of functions and their builds; empty runs them unsandboxed")
	limits := environments.DefaultLimits()
	limits.CPU = resourceFlag("default-cpu", limits.CPU.String(), "default sum of an environment's CPU requests")
	limits.Memory = resourceFlag("default-memory", limits.Memory.String(), "default sum of an environment's memory limits")
	limits.Storage = resourceFlag("default-storage", limits.Storage.String(), "default sum of an environment's volumes")
	limits.Pods = resourceFlag("default-pods", limits.Pods.String(), "default number of an environment's pods")
	limits.EventLog = resourceFlag("default-event-log", limits.EventLog.String(), "default size of an environment's event log")
	sleepAfter := flag.Duration("default-sleep-after", 0, "default time without a request after which an environment's services stop, until the next request; 0 never stops them. Needs something in front that marks and wakes environments")
	awakeHours := resourceFlag("default-awake-hours", "0", "default hours that an environment may be awake in a calendar month; 0 is no limit")
	maxAwake := flag.Int("max-awake", 0, "how many environments may be awake at once; 0 is no limit")
	network := environments.DefaultNetwork()
	from := flag.String("network-from", strings.Join(network.From, ","), "namespaces whose pods may connect to every environment")
	functionsTo := flag.String("network-functions-to", strings.Join(network.FunctionsTo, ","), "namespaces that functions may connect to")
	notInternet := flag.String("network-not-internet", strings.Join(network.NotInternet, ","), "address ranges that functions may not reach: the cluster's pods, services and nodes")
	metadata := flag.String("network-metadata-server", "", "IP:PORT list of the cloud's metadata server, for functions with spec.cloudIdentity; only where it gives pods the credentials of their own service account, not the node's")
	sharedPostgres := flag.String("shared-postgres", "", "connection URI of one Postgres server that gives each environment a database, instead of a server of its own; for a superuser, with the password in $PGPASSWORD; $"+pgconnect.CAFileEnv+" names the server's CA")
	appValues := flag.String("app-values", "", "file with the values of the flyerbase-env chart for environments with a spec.app; empty leaves them alone")
	functionsImage := flag.String("app-functions-image", "", "image that runs the functions in a spec.app (migrate/firebase-bridge/Dockerfile), in the RuntimeClass of -function-runtime; empty takes the digest at images.digests.flyerbase-app-functions of -app-values, and without one an app that has some is refused")
	exportAddr := flag.String("export-addr", "", "address that serves the file with which an app moves to another cluster (deploy/environments/export); empty serves none")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	opts.EncoderConfigOptions = []zap.EncoderConfigOption{telemetry.ControllerLogs}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)).WithValues("service", "flyerbase-environments"))
	log := ctrl.Log.WithName("flyerbase-environments")

	network.From, network.FunctionsTo, network.NotInternet = split(*from), split(*functionsTo), split(*notInternet)
	var err error
	if network.MetadataServer, err = environments.ParseMetadataServer(*metadata); err != nil {
		log.Error(err, "-network-metadata-server")
		os.Exit(2)
	}
	if err := environments.Validate(limits); err != nil {
		log.Error(err, "limits")
		os.Exit(2)
	}
	if *natsServers < 1 || *natsReplicas < 1 || *natsReplicas > *natsServers {
		log.Error(errors.New("-nats-replicas must be between 1 and -nats-servers"), "flags")
		os.Exit(2)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		log.Error(err, "scheme")
		os.Exit(1)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		log.Error(err, "scheme")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		// Reading through the cache would list every Secret in the cluster.
		Client:           client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}, &corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Pod{}, &v1alpha1.Function{}, &v1alpha1.BatchJob{}}}},
		LeaderElectionID: "environments.flyerbase.dev",
	})
	if err != nil {
		log.Error(err, "manager")
		os.Exit(1)
	}
	var databases *environments.Databases
	if *sharedPostgres != "" {
		// The pool connects when it is first used, so a server that is down
		// doesn't keep the controller from starting.
		admin, err := pgconnect.New(context.Background(), *sharedPostgres)
		if err != nil {
			log.Error(err, "-shared-postgres")
			os.Exit(2)
		}
		databases = &environments.Databases{Admin: admin, CAFile: os.Getenv(pgconnect.CAFileEnv)}
	}
	accounts := &environments.Accounts{Client: mgr.GetClient(), Namespace: *natsNamespace, URL: *natsURL,
		Servers: *natsServers, Replicas: *natsReplicas, Capacity: natsCapacity.Value()}
	// NATS waits for the accounts file, so write it before there is any
	// environment.
	if err := mgr.Add(manager.RunnableFunc(accounts.Init)); err != nil {
		log.Error(err, "accounts")
		os.Exit(1)
	}
	if err := (&environments.Reconciler{Client: mgr.GetClient(), NATS: accounts, Databases: databases, NATSReplicas: *natsReplicas, Defaults: limits,
		Network: network, FunctionRuntime: *functionRuntime, Retry: 5 * time.Second}).SetupWithManager(mgr); err != nil {
		log.Error(err, "controller")
		os.Exit(1)
	}
	sleep := v1alpha1.EnvironmentLimits{SleepAfter: &metav1.Duration{Duration: *sleepAfter}}
	if !awakeHours.IsZero() {
		sleep.AwakeHours = awakeHours
	}
	if err := (&environments.Sleeper{Client: mgr.GetClient(), Defaults: sleep, MaxAwake: *maxAwake, Retry: 10 * time.Second}).SetupWithManager(mgr); err != nil {
		log.Error(err, "sleep controller")
		os.Exit(1)
	}
	if *appValues != "" {
		values, err := os.ReadFile(*appValues)
		if err != nil {
			log.Error(err, "-app-values")
			os.Exit(2)
		}
		if err := (&environments.Apps{Client: mgr.GetClient(), Values: string(values), FunctionsImage: *functionsImage, FunctionRuntime: *functionRuntime}).SetupWithManager(mgr); err != nil {
			log.Error(err, "app controller")
			os.Exit(2)
		}
	}
	if *exportAddr != "" {
		kube, err := kubernetes.NewForConfig(mgr.GetConfig())
		if err != nil {
			log.Error(err, "export")
			os.Exit(1)
		}
		if err := mgr.Add(&environments.Exporter{Mover: environments.Mover{Client: mgr.GetClient(), NATSURL: *natsURL}, Addr: *exportAddr, Kube: kube}); err != nil {
			log.Error(err, "export")
			os.Exit(1)
		}
	}
	_ = mgr.AddHealthzCheck("healthz", healthz.Ping)
	_ = mgr.AddReadyzCheck("readyz", healthz.Ping)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "run")
		os.Exit(1)
	}
}

// resourceFlag is a flag that takes a quantity, such as 10Gi.
func resourceFlag(name, value, usage string) *resource.Quantity {
	v := &resource.QuantityValue{Quantity: resource.MustParse(value)}
	flag.Var(v, name, usage)
	return &v.Quantity
}

func split(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' })
}
