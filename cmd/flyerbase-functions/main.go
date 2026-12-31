// Command flyerbase-functions is the Function controller: it runs each
// Function as a Knative Service and writes each namespace's triggers for the
// dispatcher. See docs/functions.md.
package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	metricsAddr := flag.String("metrics-addr", ":8080", "metrics address")
	probeAddr := flag.String("probe-addr", ":8081", "health probe address")
	leaderElect := flag.Bool("leader-elect", true, "elect a leader, so replicas can run side by side")
	registry := flag.String("registry", "", "image repository prefix for builds from source, such as kind-registry:5000/functions; empty refuses source")
	insecure := flag.Bool("insecure-registry", false, "the registry is plain HTTP (local kind registry)")
	builderImage := flag.String("builder-image", functions.DefaultBuilderImage, "Cloud Native Buildpacks builder")
	fetchImage := flag.String("fetch-image", functions.DefaultFetchImage, "image with git, wget and tar that fetches the source")
	pushSecret := flag.String("push-secret", "", "dockerconfigjson Secret in each function namespace that may push to the registry")
	maxTimeout := flag.Duration("max-timeout", functions.DefaultMaxTimeout, "longest timeout a Function may ask for; no more than max-revision-timeout-seconds in Knative's config-defaults")
	opts := zap.Options{EncoderConfigOptions: []zap.EncoderConfigOption{telemetry.ControllerLogs}}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)).WithValues("service", "flyerbase-functions"))
	log := ctrl.Log.WithName("flyerbase-functions")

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
		LeaderElectionID:       "functions.flyerbase.dev",
	})
	if err != nil {
		log.Error(err, "manager")
		os.Exit(1)
	}
	if err := (&functions.Reconciler{Client: mgr.GetClient(), MaxTimeout: *maxTimeout, Builder: &functions.Builder{
		Registry: *registry, Insecure: *insecure, BuilderImage: *builderImage,
		FetchImage: *fetchImage, PushSecret: *pushSecret,
	}}).SetupWithManager(mgr); err != nil {
		log.Error(err, "controller")
		os.Exit(1)
	}
	if err := (&functions.BatchReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		log.Error(err, "jobs controller")
		os.Exit(1)
	}
	_ = mgr.AddHealthzCheck("healthz", healthz.Ping)
	_ = mgr.AddReadyzCheck("readyz", healthz.Ping)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "run")
		os.Exit(1)
	}
}
