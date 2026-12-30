// Command flyerbase-front serves every environment of a shared cluster under
// one wildcard host, and wakes those that sleep. See docs/projects.md.
package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/front"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	telemetry.Logs("flyerbase-front")
	limits := front.DefaultLimits()
	addr := flag.String("addr", ":8080", "address to serve the environments on; put a gateway in front that sets X-Forwarded-For")
	probeAddr := flag.String("probe-addr", ":8081", "health probe address")
	metricsAddr := flag.String("metrics-addr", ":9090", "metrics address")
	domain := flag.String("domain", "", "the environments are at {project}.DOMAIN and {project}--{environment}.DOMAIN")
	defaultEnv := flag.String("default-env", "prod", "the environment at {project}.DOMAIN")
	touch := flag.Duration("touch", time.Minute, "how often an environment in use is marked as such; well under the shortest time after which one sleeps")
	wake := flag.Duration("wake", 45*time.Second, "how long a request waits for its environment to start")
	flag.Float64Var(&limits.Rate, "rate", limits.Rate, "requests per second for each environment, in each replica")
	flag.IntVar(&limits.Burst, "burst", limits.Burst, "requests at once for each environment, in each replica")
	flag.Int64Var(&limits.Open, "open", limits.Open, "open requests and connections for each environment, in each replica")
	flag.Int64Var(&limits.BytesPerDay, "bytes-per-day", limits.BytesPerDay, "bytes that each environment may send in a day, in each replica")
	flag.Int64Var(&limits.Body, "body", limits.Body, "largest request, in bytes")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("flyerbase-front")
	fail := func(err error, what string) {
		log.Error(err, what)
		os.Exit(1)
	}
	if *domain == "" || *touch <= 0 {
		fail(errors.New("-domain is required, and -touch must be more than 0"), "flags")
	}

	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		fail(err, "scheme")
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{Scheme: scheme,
		Metrics: metricsserver.Options{BindAddress: *metricsAddr}, HealthProbeBindAddress: *probeAddr})
	if err != nil {
		fail(err, "manager")
	}
	// Not ready before it knows the environments: it would answer that there
	// is no such app.
	if _, err := mgr.GetCache().GetInformer(context.Background(), &v1alpha1.Environment{}); err != nil {
		fail(err, "cache")
	}
	s := &front.Server{Client: mgr.GetClient(), Domain: strings.ToLower(*domain), DefaultEnv: *defaultEnv, Limits: limits, Touch: *touch, Wake: *wake}
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	if err := errors.Join(
		mgr.Add(manager.RunnableFunc(s.Run)),
		mgr.Add(&manager.Server{Name: "front", Server: srv}),
		mgr.AddHealthzCheck("healthz", healthz.Ping),
		mgr.AddReadyzCheck("readyz", func(r *http.Request) error {
			ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
			defer cancel()
			if !mgr.GetCache().WaitForCacheSync(ctx) {
				return errors.New("the environments are not read yet")
			}
			return nil
		}),
	); err != nil {
		fail(err, "manager")
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		fail(err, "run")
	}
}
