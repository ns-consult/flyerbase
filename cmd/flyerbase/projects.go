package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	chart "github.com/ns-consult/flyerbase/deploy/charts/flyerbase-env"
	"github.com/ns-consult/flyerbase/examples/quickstart"
	"github.com/ns-consult/flyerbase/internal/environments"
)

const projectsUsage = `usage: flyerbase projects <command> [flags]

  create <project>  make a project environment and install Flyerbase in it.
                    Run it again to add an environment or finish a failed one
  list              list the environments and whether they are ready
  delete <project>  delete a project, or with -env one environment, and all
                    its data
  export <project>  write an environment that has a spec.app to one file: its
                    data, accounts, rules and page, and the project's board
  import <file>     start what is in such a file on this cluster, and put its
                    code in a folder
  open <project>    the pages of the project's board here, in your browser:
                    its roadmap, agents and releases
  join <project> <tool>
                    a folder for an agent, such as claude-code, that works on
                    the project while it is open

The cluster needs the Environment controller (docs/projects.md). create also
needs helm.

Flags:
  -env NAME           environment (default dev); delete: only this one
  -context NAME       kubeconfig context (default: the current one)
  -timeout DURATION   how long to wait (default 10m)
create:
  -name TEXT          display name of a new project
  -cpu, -memory, -storage, -pods, -event-log QUANTITY
                      limits of a new environment (default: the project's)
  -sleep-after DURATION, -awake-hours N
                      when a new environment that nobody uses goes to sleep,
                      and how many hours a month it may be awake
  -rules DIR          Cedar policies and schema (default: the quickstart's
                      notes rules)
  -f FILE, -set K=V   chart values over the minimal profile, as in helm;
                      both may repeat
  -no-install         make the environment only, for Argo CD to fill
export, import:
  -o FILE             export: where to (default {project}-{env}.tar)
  -code DIR           import: where the code goes (default {project})
open, join:
  -env NAME           open: the environment that people use (default prod)
  -port N             open: where it answers, on this computer only
                      (default 4519)
  -code DIR           where the code is (default {project})
  -o DIR              join: the new folder (default {project}-{tool})
export, import, open:
  -nats-namespace NS  where NATS runs (default nats)
  -nats URL           reach NATS there rather than through a port-forward
delete:
  -confirm NAME       the project, or {project}-{env} with -env. There is no
                      undo`

type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, ",") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

type projects struct {
	client client.Client
	// helm runs helm with these arguments.
	helm    func(ctx context.Context, args ...string) error
	out     io.Writer
	timeout time.Duration
	poll    time.Duration
}

func projectsCmd(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("projects", flag.ContinueOnError)
	fl.Usage = func() { fmt.Fprintln(os.Stderr, projectsUsage) }
	env := fl.String("env", "", "")
	kubeContext := fl.String("context", "", "")
	timeout := fl.Duration("timeout", 10*time.Minute, "")
	name := fl.String("name", "", "")
	confirm := fl.String("confirm", "", "")
	rules := fl.String("rules", "", "")
	noInstall := fl.Bool("no-install", false, "")
	output := fl.String("o", "", "")
	code := fl.String("code", "", "")
	natsNamespace := fl.String("nats-namespace", "nats", "")
	natsURL := fl.String("nats", "", "")
	port := fl.Int("port", openPort, "")
	var o createOptions
	fl.Var(&o.files, "f", "")
	fl.Var(&o.sets, "set", "")
	for flagName, dst := range map[string]**resource.Quantity{"cpu": &o.limits.CPU, "memory": &o.limits.Memory,
		"storage": &o.limits.Storage, "pods": &o.limits.Pods, "event-log": &o.limits.EventLog, "awake-hours": &o.limits.AwakeHours} {
		fl.Func(flagName, "", func(v string) error {
			q, err := resource.ParseQuantity(v)
			*dst = &q
			return err
		})
	}
	fl.Func("sleep-after", "", func(v string) error {
		d, err := time.ParseDuration(v)
		o.limits.SleepAfter = &metav1.Duration{Duration: d}
		return err
	})
	var pos []string
	for {
		if err := fl.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fl.NArg() == 0 {
			break
		}
		pos = append(pos, fl.Arg(0))
		args = fl.Args()[1:]
	}
	wrong := func() error { fl.Usage(); return errors.New("missing or wrong arguments") }
	want := 2
	if len(pos) > 0 && pos[0] == "list" {
		want = 1
	} else if len(pos) > 0 && pos[0] == "join" {
		want = 3
	}
	if len(pos) != want {
		return wrong()
	}
	if pos[0] == "join" {
		return join(context.Background(), pos[1], pos[2], *code, *output, stdout)
	}

	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: *kubeContext})
	cfg, err := loader.ClientConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	p := &projects{client: c, out: stdout, timeout: *timeout, poll: time.Second, helm: func(ctx context.Context, args ...string) error {
		if *kubeContext != "" {
			args = append(args, "--kube-context", *kubeContext)
		}
		cmd := exec.CommandContext(ctx, "helm", args...)
		cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
		return cmd.Run()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	switch pos[0] {
	case "create":
		o.project, o.env, o.displayName, o.rules, o.install = pos[1], *env, *name, *rules, !*noInstall
		if o.env == "" {
			o.env = "dev"
		}
		return p.create(ctx, o)
	case "list":
		return p.list(ctx)
	case "export", "import", "open":
		if pos[0] == "open" { // it has no end
			ctx = context.Background()
		}
		if *natsURL == "" {
			if *natsURL, err = forwardNATS(ctx, cfg, c, *natsNamespace); err != nil {
				return err
			}
		}
		m := &environments.Mover{Client: c, NATSURL: *natsURL, Say: func(format string, args ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", args...) }}
		if pos[0] == "open" {
			return p.open(ctx, cfg, m, pos[1], cmp.Or(*env, "prod"), *code, *port)
		}
		if pos[0] == "import" {
			return p.importFile(ctx, m, pos[1], *code)
		}
		return p.export(ctx, m, pos[1], cmp.Or(*env, "dev"), *output)
	case "delete":
		return p.delete(ctx, pos[1], *env, *confirm)
	}
	return wrong()
}

type createOptions struct {
	project, env, displayName, rules string
	limits                           v1alpha1.EnvironmentLimits
	files, sets                      repeated
	install                          bool
}

// wake marks the environment as in use, so that it isn't asleep while its
// services start.
func (p *projects) wake(ctx context.Context, env *v1alpha1.Environment) error {
	if c := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionAwake); c != nil && c.Status == metav1.ConditionFalse &&
		(c.Reason == v1alpha1.ReasonPaused || c.Reason == v1alpha1.ReasonAwakeHoursUsed) {
		return fmt.Errorf("environment %s is asleep: %s", env.Name, c.Message)
	}
	before := client.MergeFrom(env.DeepCopy())
	metav1.SetMetaDataAnnotation(&env.ObjectMeta, v1alpha1.LastActiveAnnotation, time.Now().UTC().Format(time.RFC3339))
	return p.client.Patch(ctx, env, before)
}

func (p *projects) create(ctx context.Context, o createOptions) error {
	if o.install {
		if _, err := exec.LookPath("helm"); err != nil {
			return errors.New("helm is not installed (https://helm.sh/docs/intro/install); or use -no-install")
		}
	}
	// Read the rules before making anything, so a wrong path leaves nothing.
	rules, err := readRules(o.rules)
	if err != nil {
		return err
	}
	project := &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: o.project}, Spec: v1alpha1.ProjectSpec{DisplayName: o.displayName}}
	if err := p.client.Create(ctx, project); err == nil {
		_, _ = fmt.Fprintf(p.out, "created project %s\n", o.project)
	} else if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return errors.New("this cluster has no Project resource: install deploy/environments first (docs/projects.md)")
	} else if !apierrors.IsAlreadyExists(err) {
		return err
	}
	key := client.ObjectKey{Name: o.project + "-" + o.env}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: key.Name},
		Spec: v1alpha1.EnvironmentSpec{Project: o.project, Environment: o.env, Limits: o.limits}}
	if err := p.client.Create(ctx, env); err == nil {
		_, _ = fmt.Fprintf(p.out, "created environment %s\n", key.Name)
	} else if !apierrors.IsAlreadyExists(err) {
		return err
	}

	_, _ = fmt.Fprintln(p.out, "waiting for its namespace, network policies, quota and NATS account (up to about a minute)")
	last := "the Environment controller has not answered; is it running?"
	for {
		if err := p.client.Get(ctx, key, env); err != nil && ctx.Err() == nil {
			return err
		}
		cond := meta.FindStatusCondition(env.Status.Conditions, "Ready")
		if cond != nil && cond.ObservedGeneration == env.Generation {
			if cond.Status == metav1.ConditionTrue {
				break
			}
			last = cond.Reason + ": " + cond.Message
			// These don't pass by themselves.
			if cond.Reason == "NoCapacity" || cond.Reason == "NamespaceExists" {
				return fmt.Errorf("environment %s: %s", key.Name, last)
			}
		}
		if !p.sleep(ctx) {
			return fmt.Errorf("environment %s is not ready after %s: %s", key.Name, p.timeout, last)
		}
	}
	// The CRD ties name, project and environment together, but an existing
	// a-b/c answers to the name of a/b-c.
	if env.Spec.Project != o.project || env.Spec.Environment != o.env {
		return fmt.Errorf("%s is environment %s of project %s; choose another name", key.Name, env.Spec.Environment, env.Spec.Project)
	}
	if env.Spec.App != nil {
		return fmt.Errorf("%s runs its spec.app, which the controller installs: change it there", key.Name)
	}
	ns := env.Status.Namespace
	if !o.install {
		_, _ = fmt.Fprintf(p.out, "environment %s is ready: install the flyerbase-env chart in namespace %s with nats.nkeySecret=%s and nats.replicas=%d\n",
			key.Name, ns, environments.SeedSecret, env.Status.NATSReplicas)
		return nil
	}

	if err := p.wake(ctx, env); err != nil {
		return err
	}
	if err := environments.EnsureSigningKey(ctx, p.client, ns); err != nil {
		return err
	}
	if err := p.applyRules(ctx, ns, rules, o.rules != ""); err != nil {
		return err
	}
	// For flyerbase deploy, which changes it.
	if err := client.IgnoreAlreadyExists(p.client.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: environments.IndexesConfigMap}, Data: map[string]string{indexesKey: `{"indexes": []}`}})); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "flyerbase-chart-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.CopyFS(dir, chart.FS); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(p.out, "installing Flyerbase (a few minutes)")
	args := []string{"upgrade", "--install", key.Name, dir, "--namespace", ns}
	// Helm keeps each release in a Secret.
	var releases corev1.SecretList
	if err := p.client.List(ctx, &releases, client.InNamespace(ns), client.MatchingLabels{"owner": "helm", "name": key.Name}); err != nil {
		return err
	}
	if len(releases.Items) > 0 {
		// A second run keeps the values that it isn't given again.
		args = append(args, "--reset-then-reuse-values")
	} else {
		args = append(args, "--values", filepath.Join(dir, "values-minimal.yaml"))
		if o.rules == "" {
			args = append(args, "--set", "data.types.notes=Note")
		}
	}
	for _, f := range o.files {
		args = append(args, "--values", f)
	}
	for _, s := range o.sets {
		args = append(args, "--set", s)
	}
	if env.Status.PostgresSecret != "" {
		args = append(args, "--set", "postgres.create=false", "--set", "postgres.existingSecret="+env.Status.PostgresSecret,
			"--set", "postgres.tls.caSecret="+env.Status.PostgresCASecret)
	}
	// Last, so no value moves the release to another project's identity.
	args = append(args, "--set", "project="+o.project, "--set", "env="+o.env,
		"--set", "nats.nkeySecret="+environments.SeedSecret, "--set", fmt.Sprintf("nats.replicas=%d", env.Status.NATSReplicas),
		"--set", "auth.keysSecret="+environments.SigningKeySecret, "--set", "rules.existingConfigMap="+environments.RulesConfigMap,
		"--set", "data.indexesConfigMap="+environments.IndexesConfigMap,
		"--wait", "--timeout", p.timeout.String())
	if err := p.helm(ctx, args...); err != nil {
		return fmt.Errorf("helm: %w; run the same command again once it is fixed", err)
	}
	_, _ = fmt.Fprintf(p.out, `%s is ready. To try it from this machine:

  kubectl -n %s port-forward svc/flyerbase-auth 8080 &
  kubectl -n %s port-forward svc/flyerbase-data 8081:8080 &
  curl -X POST http://localhost:8080/v1/accounts:signInAnonymously

Its rules are in ConfigMap %s: change them with
  flyerbase projects create %s -env %s -rules DIR
or deploy them with the rest of an app: flyerbase deploy -h
`, key.Name, ns, ns, environments.RulesConfigMap, o.project, o.env)
	return nil
}

func (p *projects) applyRules(ctx context.Context, ns string, rules map[string]string, replace bool) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: environments.RulesConfigMap}, Data: rules}
	err := p.client.Create(ctx, cm)
	if !apierrors.IsAlreadyExists(err) || !replace {
		return client.IgnoreAlreadyExists(err)
	}
	return p.client.Update(ctx, cm)
}

// readRules reads the .cedar and .cedarschema files in dir, or the
// quickstart's.
func readRules(dir string) (map[string]string, error) {
	var from fs.FS
	if dir == "" {
		sub, err := fs.Sub(quickstart.Rules, "rules")
		if err != nil {
			return nil, err
		}
		from = sub
	} else {
		from = os.DirFS(dir)
	}
	entries, err := fs.ReadDir(from, ".")
	if err != nil {
		return nil, fmt.Errorf("rules: %w", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); e.IsDir() || (ext != ".cedar" && ext != ".cedarschema") {
			continue
		}
		b, err := fs.ReadFile(from, e.Name())
		if err != nil {
			return nil, err
		}
		out[e.Name()] = string(b)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no .cedar or .cedarschema files in %s", dir)
	}
	return out, nil
}

func (p *projects) list(ctx context.Context) error {
	var envs v1alpha1.EnvironmentList
	if err := p.client.List(ctx, &envs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(p.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "PROJECT\tENV\tNAMESPACE\tREADY")
	for _, e := range envs.Items {
		ready := "waiting for the controller"
		if c := meta.FindStatusCondition(e.Status.Conditions, "Ready"); c != nil {
			if ready = "yes"; c.Status != metav1.ConditionTrue {
				ready = "no: " + c.Reason
			}
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.Spec.Project, e.Spec.Environment, e.Status.Namespace, ready)
	}
	return w.Flush()
}

func (p *projects) delete(ctx context.Context, project, env, confirm string) error {
	var envs v1alpha1.EnvironmentList
	if err := p.client.List(ctx, &envs); err != nil {
		return err
	}
	var going []string
	for _, e := range envs.Items {
		if e.Spec.Project == project && (env == "" || e.Spec.Environment == env) {
			going = append(going, e.Name)
		}
	}
	var target client.Object = &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: project}}
	name := project
	if env != "" {
		name = project + "-" + env
		target = &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if len(going) == 0 {
			return fmt.Errorf("project %s has no environment %s", project, env)
		}
	}
	if confirm != name {
		return fmt.Errorf("this deletes every document, user and event of %s, with no undo; to go ahead add -confirm %s",
			describe(going), name)
	}
	if err := p.client.Delete(ctx, target); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "deleting %s\n", name)
	for _, e := range going {
		for {
			err := p.client.Get(ctx, client.ObjectKey{Name: e}, &v1alpha1.Environment{})
			if apierrors.IsNotFound(err) {
				break
			}
			if err != nil && ctx.Err() == nil {
				return err
			}
			if !p.sleep(ctx) {
				return fmt.Errorf("%s is still being deleted after %s", e, p.timeout)
			}
		}
		_, _ = fmt.Fprintf(p.out, "deleted %s\n", e)
	}
	return nil
}

func describe(envs []string) string {
	if len(envs) == 0 {
		return "a project with no environments"
	}
	return strings.Join(envs, ", ")
}

func (p *projects) sleep(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(p.poll):
		return true
	}
}
