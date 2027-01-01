package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/share"
)

const deployUsage = `usage: flyerbase deploy -project P -env E [flags] [FILE]
       flyerbase deploy [-hosted] [-pull] [-done ITEM -note TEXT] [-url URL]

The second form is for an app on the hosted Flyerbase (` + cloudURL + `). In the
folder that you got there, flyerbase deploy is enough. It puts app/ and rules/ on the
app's beta, together with what others changed, whose changes come into the folder.
-pull only does the latter. -done finishes an item of the app's roadmap with it, and
-note says what is new. The same works for an app of your own that flyerbase projects
open has open, in a folder that flyerbase projects join made. The app's key is in .flyerbase/key or $FLYERBASE_KEY. The
rest is about an environment of your own.

Takes an app to an environment: its indexes, rules, functions and sites, in that
order. FILE (default flyerbase.yaml) says where they are, from its own directory. Each
part may be left out:

  rules: rules                      # directory of a Cedar ruleset
  indexes: firestore.indexes.json
  functions:
    codebase: shop
    files: [functions]              # files or directories of Function resources
    env: .env                       # variables for all of them, and .env.E for environment E
    prune: true                     # delete the codebase's others
  sites:
    www: {dir: dist, config: firebase.json}

Every part is checked before anything changes. Then each waits until it is live, and
if one fails the later ones aren't started: code that needs a new index runs once the
index is ready. Run it again after a failure. A run without a change changes nothing.

It uses your kubeconfig, and for sites the environment's deploy API at -url with
the CI job's identity token (docs/deploy.md). The status is 0 if everything is live.

Flags:
  -project P, -env E  the environment
  -namespace NS       its namespace, for a cluster without the Environment controller
  -context NAME       kubeconfig context (default: the current one)
  -url URL            the environment's API, for sites
  -auth-url URL, -job-token-file FILE, -audience A
                      as for flyerbase hosting
  -channel C          the sites' channel (default live)
  -timeout DURATION   how long to wait for each part (default 10m)
  -dry-run            only say what would change
  -json               print the report as JSON; progress goes to standard error`

// What became of a part.
const (
	partChanged    = "changed"
	partUnchanged  = "unchanged"
	partFailed     = "failed"
	partNotStarted = "not started"
)

// partDeleted is the message of a changed function that goes.
const partDeleted = "deleted"

// deployedPart is a line of the report.
type deployedPart struct {
	Kind    string `json:"kind"` // indexes, rules, function or site
	Name    string `json:"name,omitempty"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

type deployReport struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	// Live says that the environment runs all of the app as the files have it.
	Live   bool            `json:"live"`
	DryRun bool            `json:"dryRun,omitempty"`
	Parts  []*deployedPart `json:"parts"`
	// Warnings are about what the deploy doesn't stop at.
	Warnings []string `json:"warnings,omitempty"`
}

// appFile is flyerbase.yaml.
type appFile struct {
	Rules     string `json:"rules,omitempty"`
	Indexes   string `json:"indexes,omitempty"`
	Functions *struct {
		Codebase string   `json:"codebase"`
		Files    []string `json:"files"`
		Prune    bool     `json:"prune,omitempty"`
		Env      string   `json:"env,omitempty"`
	} `json:"functions,omitempty"`
	Sites map[string]struct {
		Dir    string `json:"dir"`
		Config string `json:"config,omitempty"`
	} `json:"sites,omitempty"`
}

const (
	indexesKey = "indexes.json"
	rulesMount = "/etc/flyerbase/rules"
	indexMount = "/etc/flyerbase/indexes"
)

// appDeploy takes one app to one environment.
type appDeploy struct {
	client client.Client
	// reach gives the address at which a pod's port is reached, until ctx ends.
	reach func(ctx context.Context, pod string, port int) (string, error)
	sites sites // nil without a deploy API
	out   io.Writer

	project, env, namespace, channel string
	timeout, poll                    time.Duration
	dryRun                           bool
}

// step is a part of the app, or all functions of it, in two halves.
type step struct {
	parts []*deployedPart
	check func(context.Context) error // changes nothing
	do    func(context.Context) error // and waits until it is live
	// calls has the functions that a site's rewrites lead to, once it is checked.
	calls []hosting.Rewrite
}

func deployCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, deployUsage) }
	a := &appDeploy{out: stdout, poll: time.Second}
	fs.StringVar(&a.project, "project", "", "")
	fs.StringVar(&a.env, "env", "", "")
	fs.StringVar(&a.namespace, "namespace", "", "")
	fs.StringVar(&a.channel, "channel", hosting.Live, "")
	fs.DurationVar(&a.timeout, "timeout", 10*time.Minute, "")
	fs.BoolVar(&a.dryRun, "dry-run", false, "")
	kubeContext := fs.String("context", "", "")
	asJSON := fs.Bool("json", false, "")
	remote := addRemoteFlags(fs)
	hosted := fs.Bool("hosted", false, "")
	pull := fs.Bool("pull", false, "")
	done := fs.String("done", "", "")
	note := fs.String("note", "", "")
	file := ""
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if file != "" {
			return errors.New("want one file")
		}
		file, args = fs.Arg(0), fs.Args()[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if *hosted || *pull || *done != "" || *note != "" || (len(given) == 0 && file == "" && isCloudFolder(".")) {
		for name := range given {
			if !slices.Contains([]string{"hosted", "pull", "done", "note", "url"}, name) {
				return fmt.Errorf("-%s is for an environment of your own, not for a hosted app", name)
			}
		}
		if (*note != "" && *done == "") || (*pull && *done != "") {
			return errors.New("-note goes with -done, and -done not with -pull")
		}
		if file != "" {
			return errors.New("a hosted app is the folder that you are in: want no file")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return toCloud(ctx, ".", fs.Lookup("url").Value.String(), *pull, *done, *note, stdout)
	}
	if a.project == "" || a.env == "" {
		fs.Usage()
		return errors.New("want -project and -env")
	}
	file = cmp.Or(file, "flyerbase.yaml")
	app, err := readAppFile(file)
	if err != nil {
		return err
	}
	if *asJSON {
		a.out = stderr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if len(app.Sites) > 0 {
		api, err := remote.open(fs, a.project, a.env)
		if err != nil {
			return err
		}
		if api == nil {
			return errors.New("the app has sites, so this needs -url, the environment's API")
		}
		a.sites = hosting.Remote{Client: *api}
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: *kubeContext}).ClientConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	if a.client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	a.reach = func(ctx context.Context, pod string, port int) (string, error) {
		local, err := forwardPod(ctx, cfg, a.namespace, pod, port)
		return fmt.Sprintf("http://127.0.0.1:%d", local), err
	}
	if err := a.find(ctx); err != nil {
		return err
	}
	report, err := a.run(ctx, app, filepath.Dir(file))
	if report != nil {
		if perr := report.print(stdout, *asJSON); perr != nil && err == nil {
			err = perr
		}
	}
	return err
}

func readAppFile(name string) (*appFile, error) {
	b, err := os.ReadFile(name) //nolint:gosec // the caller's own path
	if err != nil {
		return nil, err
	}
	var app appFile
	if err := yaml.UnmarshalStrict(b, &app); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if app.Rules == "" && app.Indexes == "" && app.Functions == nil && len(app.Sites) == 0 {
		return nil, fmt.Errorf("%s: it names no rules, indexes, functions or sites", name)
	}
	if f := app.Functions; f != nil && (f.Codebase == "" || len(f.Files) == 0) {
		return nil, fmt.Errorf("%s: functions needs codebase and files", name)
	}
	for site, s := range app.Sites {
		if s.Dir == "" {
			return nil, fmt.Errorf("%s: the site %s needs dir", name, site)
		}
	}
	return &app, nil
}

// find gets the environment's namespace, and wakes the environment if it sleeps.
func (a *appDeploy) find(ctx context.Context) error {
	if a.namespace != "" {
		return nil
	}
	name := a.project + "-" + a.env
	var env v1alpha1.Environment
	err := a.client.Get(ctx, client.ObjectKey{Name: name}, &env)
	switch {
	case meta.IsNoMatchError(err) || apierrors.IsForbidden(err):
		return fmt.Errorf("can't look the environment up, so give its -namespace: %w", err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("the cluster has no environment %s: make it with flyerbase projects create %s -env %s, or give its -namespace", name, a.project, a.env)
	case err != nil:
		return err
	case env.Spec.Project != a.project || env.Spec.Environment != a.env:
		return fmt.Errorf("%s is environment %s of project %s", name, env.Spec.Environment, env.Spec.Project)
	case env.Status.Namespace == "":
		return fmt.Errorf("environment %s isn't ready yet: see flyerbase projects list", name)
	}
	a.namespace = env.Status.Namespace
	if a.dryRun {
		return nil
	}
	return (&projects{client: a.client}).wake(ctx, &env)
}

// run gives a report too if it fails once it has looked at the parts.
func (a *appDeploy) run(ctx context.Context, app *appFile, dir string) (*deployReport, error) {
	in := func(name string) string {
		if filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(dir, name)
	}
	var steps []*step
	if app.Indexes != "" {
		steps = append(steps, a.indexes(in(app.Indexes)))
	}
	if app.Rules != "" {
		steps = append(steps, a.rules(in(app.Rules)))
	}
	if f := app.Functions; f != nil {
		files := make([]string, len(f.Files))
		for i, name := range f.Files {
			files[i] = in(name)
		}
		var env []string
		if f.Env != "" {
			env = a.envFiles(in(f.Env))
		}
		steps = append(steps, a.functions(f.Codebase, files, env, f.Prune))
	}
	for _, name := range slices.Sorted(maps.Keys(app.Sites)) {
		s := app.Sites[name]
		config := s.Config
		if config != "" {
			config = in(config)
		}
		steps = append(steps, a.site(name, in(s.Dir), config))
	}
	report := &deployReport{Project: a.project, Environment: a.env, DryRun: a.dryRun}
	list := func() { // again, since the functions may find one more to delete
		report.Parts = nil
		for _, s := range steps {
			report.Parts = append(report.Parts, s.parts...)
		}
	}

	wrong := false
	for _, s := range steps {
		if err := s.check(ctx); err != nil {
			s.failed(err)
			wrong = true
		}
	}
	list()
	if wrong {
		for _, p := range report.Parts {
			if p.State != partFailed {
				p.State, p.Message = partNotStarted, ""
			}
		}
		return report, errors.New("nothing is changed: a part of the app isn't right")
	}
	report.Warnings = a.deadEnds(ctx, steps)
	if a.dryRun {
		return report, nil
	}
	for _, s := range steps {
		for _, p := range s.parts {
			p.State, p.Message = partNotStarted, ""
		}
	}
	for _, s := range steps {
		if err := s.do(ctx); err != nil {
			s.failed(err)
			list()
			return report, errors.New("not everything is live; run it again once the failed part is mended")
		}
	}
	list()
	report.Live = true
	return report, nil
}

// failed says err of the step, unless one of its parts has said more already.
func (s *step) failed(err error) {
	for _, p := range s.parts {
		if p.State == partFailed {
			return
		}
	}
	for _, p := range s.parts {
		if p.State != partUnchanged {
			p.State, p.Message = partFailed, err.Error()
		}
	}
}

func (a *appDeploy) say(format string, args ...any) { _, _ = fmt.Fprintf(a.out, format+"\n", args...) }

// mounted is the ConfigMap that a Deployment has at a path, if it may be changed here.
func (a *appDeploy) mounted(ctx context.Context, deployment, path, value string) (*appsv1.Deployment, *corev1.ConfigMap, error) {
	var d appsv1.Deployment
	if err := a.client.Get(ctx, client.ObjectKey{Namespace: a.namespace, Name: deployment}, &d); err != nil {
		return nil, nil, err
	}
	name := configMapAt(&d, path)
	if name == "" {
		return nil, nil, fmt.Errorf("%s has no ConfigMap for this: install the chart with %s", deployment, value)
	}
	var cm corev1.ConfigMap
	if err := a.client.Get(ctx, client.ObjectKey{Namespace: a.namespace, Name: name}, &cm); err != nil {
		return nil, nil, err
	}
	if cm.Labels["app.kubernetes.io/managed-by"] == "Helm" {
		return nil, nil, fmt.Errorf("the chart's values hold this, and the next helm upgrade would take a change back: install the chart with %s instead", value)
	}
	if len(cm.OwnerReferences) > 0 {
		return nil, nil, fmt.Errorf("%s %s owns the ConfigMap %s: change it there", cm.OwnerReferences[0].Kind, cm.OwnerReferences[0].Name, name)
	}
	return &d, &cm, nil
}

func configMapAt(d *appsv1.Deployment, path string) string {
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.MountPath != path {
				continue
			}
			for _, v := range d.Spec.Template.Spec.Volumes {
				if v.Name == m.Name && v.ConfigMap != nil {
					return v.ConfigMap.Name
				}
			}
		}
	}
	return ""
}

func hasArg(d *appsv1.Deployment, prefix string) bool {
	for _, c := range d.Spec.Template.Spec.Containers {
		if slices.ContainsFunc(c.Args, func(s string) bool { return strings.HasPrefix(s, prefix) }) {
			return true
		}
	}
	return false
}

// put makes data the ConfigMap's, unless somebody changed it since it was read.
func (a *appDeploy) put(ctx context.Context, cm *corev1.ConfigMap, data map[string]string, dry bool) error {
	cm = cm.DeepCopy()
	cm.Data, cm.BinaryData = data, nil
	var opts []client.UpdateOption
	if dry {
		opts = append(opts, client.DryRunAll)
	}
	return a.client.Update(ctx, cm, opts...)
}

// configStep is a part that is a ConfigMap. load reads the files, and says what the
// ConfigMap is to hold; live asks a pod whether it uses that.
func (a *appDeploy) configStep(kind, app string, port int, load func(context.Context) (*corev1.ConfigMap, map[string]string, error),
	live func(ctx context.Context, url string) (string, error)) *step {
	part := &deployedPart{Kind: kind}
	var cm *corev1.ConfigMap
	var data map[string]string
	state := partUnchanged
	return &step{parts: []*deployedPart{part},
		check: func(ctx context.Context) error {
			var err error
			if cm, data, err = load(ctx); err != nil {
				return err
			}
			if !maps.Equal(cm.Data, data) {
				state = partChanged
				if err := a.put(ctx, cm, data, true); err != nil {
					return err
				}
			}
			part.State = state
			return nil
		},
		do: func(ctx context.Context) error {
			if state == partChanged {
				if err := a.put(ctx, cm, data, false); err != nil {
					return err
				}
			}
			a.say("%s: %s, waiting until every replica uses them", kind, state)
			if err := a.everyPod(ctx, app, port, live); err != nil {
				return fmt.Errorf("%s, but not live: %w", state, err)
			}
			part.State = state
			a.say("%s: live", kind)
			return nil
		}}
}

// errStop ends a wait, since waiting on wouldn't help.
var errStop = errors.New("")

// everyPod waits until live has nothing to say against any pod of a service.
func (a *appDeploy) everyPod(ctx context.Context, app string, port int, live func(ctx context.Context, url string) (string, error)) error {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	urls := map[string]string{}
	done := map[string]bool{}
	for {
		why := ""
		var pods corev1.PodList
		if err := a.client.List(ctx, &pods, client.InNamespace(a.namespace), client.MatchingLabels{"app.kubernetes.io/name": app}); err != nil && ctx.Err() == nil {
			return err
		}
		running := 0
		for _, pod := range pods.Items {
			if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			running++
			id := string(pod.UID)
			if done[id] {
				continue
			}
			if pod.Status.Phase != corev1.PodRunning {
				why = pod.Name + " isn't running yet"
				continue
			}
			var err error
			if urls[id] == "" {
				urls[id], err = a.reach(ctx, pod.Name, port)
			}
			not := ""
			if err == nil {
				not, err = live(ctx, urls[id])
			}
			switch {
			case errors.Is(err, errStop):
				return err
			case err != nil:
				why = pod.Name + ": " + err.Error()
				delete(urls, id) // its port-forward may have ended
			case not != "":
				why = pod.Name + ": " + not
			default:
				done[id] = true
			}
		}
		if running == 0 {
			why = "no pod of " + app + " runs"
		}
		if why == "" && ctx.Err() == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("after %s, %s", a.timeout, cmp.Or(why, "the time is up"))
		case <-time.After(a.poll):
		}
	}
}

var podHTTP = &http.Client{Timeout: 10 * time.Second}

func askPod(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := podHTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("it answers with %s", res.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (a *appDeploy) indexes(file string) *step {
	var want query.IndexConfig
	return a.configStep("indexes", "flyerbase-data", 8080,
		func(ctx context.Context) (*corev1.ConfigMap, map[string]string, error) {
			b, err := os.ReadFile(file) //nolint:gosec // the caller's own path
			if err != nil {
				return nil, nil, err
			}
			if want, err = readIndexFile(file); err != nil {
				return nil, nil, err
			}
			_, cm, err := a.mounted(ctx, "flyerbase-data", indexMount, "data.indexesConfigMap")
			return cm, map[string]string{indexesKey: string(b)}, err
		},
		func(ctx context.Context, url string) (string, error) {
			var now projection.IndexesNow
			if err := askPod(ctx, url+"/indexes", &now); err != nil {
				return "", err
			}
			if now.Revision != want.Revision {
				return "it hasn't read the new index file yet", nil
			}
			left := projection.PendingIndexes(now.Indexes, append([]query.Index{}, want.All()...))
			for _, ix := range left {
				if ix.State == projection.IndexFailed {
					return "", fmt.Errorf("the index %s can't be built: %s%w", ix.Index, ix.Error, errStop)
				}
			}
			if len(left) > 0 {
				return fmt.Sprintf("%d indexes aren't ready, %s among them", len(left), left[0].Index), nil
			}
			return "", nil
		})
}

func (a *appDeploy) rules(dir string) *step {
	var want *rules.RuleSet
	manifest := ""
	return a.configStep("rules", "flyerbase-rules", 8181,
		func(ctx context.Context) (*corev1.ConfigMap, map[string]string, error) {
			data, err := readRules(dir)
			if err != nil {
				return nil, nil, err
			}
			paths, err := os.ReadFile(filepath.Join(dir, "paths.json")) //nolint:gosec // the caller's own path
			imported := err == nil
			if imported {
				data["paths.json"] = string(paths)
				manifest = rules.ManifestID(paths)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, nil, err
			}
			d, cm, err := a.mounted(ctx, "flyerbase-rules", rulesMount, "rules.existingConfigMap")
			if err != nil {
				return nil, nil, err
			}
			switch {
			case hasArg(d, "-rollouts-bucket="):
				return nil, nil, errors.New("this environment releases its rules through rollouts (rules.rolloutsBucket), so start one instead: flyerbase rollout -h")
			case imported && !hasArg(d, "-imported"):
				return nil, nil, errors.New("these rules were imported from Firestore, and the environment doesn't expect that: install the chart with rules.imported=true")
			case !imported && hasArg(d, "-imported"):
				return nil, nil, errors.New("the environment is for imported rules (rules.imported), and these have no paths.json")
			}
			var opts []rules.LoadOption
			if name := configMapAt(d, "/etc/flyerbase/shares"); name != "" {
				var shares corev1.ConfigMap
				if err := a.client.Get(ctx, client.ObjectKey{Namespace: a.namespace, Name: name}, &shares); err != nil {
					return nil, nil, err
				}
				set, err := share.Parse([]byte(shares.Data["shares.json"]))
				if err != nil {
					return nil, nil, fmt.Errorf("the environment's shares: %w", err)
				}
				opts = append(opts, rules.WithShares(set))
			}
			if want, err = rules.LoadDir(dir, opts...); err != nil {
				return nil, nil, err
			}
			return cm, data, nil
		},
		func(ctx context.Context, url string) (string, error) {
			var now struct {
				Revision string `json:"rulesetRevision"`
			}
			if err := askPod(ctx, url+"/healthz", &now); err != nil {
				return "", err
			}
			if now.Revision != want.Revision {
				return "it doesn't enforce them yet", nil
			}
			if manifest != "" && askPod(ctx, url+"/access/v1/manifest?id="+manifest, nil) != nil {
				return "it hasn't read the new paths.json yet", nil
			}
			return "", nil
		})
}

// envFiles are the file and, after it, the one of this environment beside it. Either may
// be missing.
func (a *appDeploy) envFiles(file string) []string {
	var there []string
	for _, f := range []string{file, file + "." + a.env} {
		if _, err := os.Stat(f); err == nil {
			there = append(there, f)
		}
	}
	if len(there) == 0 {
		return []string{file} // for the error
	}
	return there
}

func (a *appDeploy) functions(codebase string, files, env []string, prune bool) *step {
	s := &step{}
	d := &deployment{client: a.client, out: a.out, namespace: a.namespace, codebase: codebase, envFiles: env, prune: prune,
		dryRun: a.dryRun, wait: a.timeout, poll: a.poll}
	fns, err := d.read(files)
	if err != nil {
		s.parts = []*deployedPart{{Kind: "functions"}}
		s.check = func(context.Context) error { return err }
		return s
	}
	for _, fn := range fns {
		s.parts = append(s.parts, &deployedPart{Kind: "function", Name: fn.Name, State: partNotStarted})
	}
	d.note = func(name, state, message string) {
		if message == state {
			message = ""
		}
		i := slices.IndexFunc(s.parts, func(p *deployedPart) bool { return p.Name == name })
		if i < 0 {
			i = len(s.parts)
			s.parts = append(s.parts, &deployedPart{Kind: "function", Name: name})
		}
		s.parts[i].State, s.parts[i].Message = state, message
	}
	var plan *deployPlan
	s.check = func(ctx context.Context) error {
		var err error
		if plan, err = d.plan(ctx, fns); err != nil {
			return err
		}
		for _, fn := range fns {
			state, what := partChanged, plan.change[fn.Name]
			if what == partUnchanged {
				state = partUnchanged
			}
			d.note(fn.Name, state, what)
		}
		if prune {
			for _, fn := range plan.extra {
				d.note(fn.Name, partChanged, partDeleted)
			}
		}
		return nil
	}
	s.do = func(ctx context.Context) error { return d.carryOut(ctx, fns, plan) }
	return s
}

func (a *appDeploy) site(name, dir, configFile string) *step {
	part := &deployedPart{Kind: "site", Name: name}
	var m *hosting.Manifest
	var local map[string]string
	s := &step{parts: []*deployedPart{part}}
	s.check = func(ctx context.Context) error {
		var err error
		if m, local, err = readSite(name, dir, configFile); err != nil {
			return err
		}
		if m.Config != nil {
			s.calls = slices.DeleteFunc(slices.Clone(m.Config.Rewrites), func(r hosting.Rewrite) bool { return r.Function == "" })
		}
		c, err := a.sites.Compare(ctx, name, a.channel, m)
		if err != nil {
			return err
		}
		part.State = partChanged
		if c.Release != "" && len(c.New)+len(c.Changed)+len(c.Gone)+len(c.Rules) == 0 {
			part.State = partUnchanged
		}
		return nil
	}
	s.do = func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, a.timeout)
		defer cancel()
		id, _, err := a.sites.Upload(ctx, name, m, local)
		if err != nil {
			return err
		}
		p, err := a.sites.Release(ctx, name, a.channel, id, event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/cli", a.project, a.env),
			AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal, Operator: operatorName()})
		if err != nil {
			return err
		}
		part.State, part.Message = partChanged, "release "+id
		if p == nil {
			part.State = partUnchanged
		}
		a.say("site %s: %s, %s serves release %s", name, part.State, a.channel, id)
		return nil
	}
	return s
}

// readSite gives the site's files as its config wants them.
func readSite(site, dir, configFile string) (*hosting.Manifest, map[string]string, error) {
	var config *hosting.Config
	var ignore *hosting.Ignore
	if configFile != "" {
		raw, err := os.ReadFile(configFile) //nolint:gosec // the caller's own path
		if err != nil {
			return nil, nil, err
		}
		if raw, err = hosting.ForSite(raw, site); err != nil {
			return nil, nil, err
		}
		if config, err = hosting.ParseConfig(raw); err != nil {
			return nil, nil, err
		}
		if ignore, err = hosting.ParseIgnore(raw); err != nil {
			return nil, nil, err
		}
	}
	m, local, _, err := hosting.ScanIgnoring(dir, ignore)
	if err != nil {
		return nil, nil, err
	}
	m.Config = config
	return m, local, nil
}

// deadEnds says which rewrites lead to a function that the environment won't have.
func (a *appDeploy) deadEnds(ctx context.Context, steps []*step) (warnings []string) {
	there := map[string]bool{}
	for _, s := range steps {
		for _, p := range s.parts {
			if p.Kind == "function" {
				there[p.Name] = p.Message != partDeleted
			}
		}
	}
	for _, s := range steps {
		for _, r := range s.calls {
			known, ok := there[r.Function]
			if !ok {
				key := client.ObjectKey{Namespace: a.namespace, Name: r.Function}
				// Whoever may not look gets no warning. A rewrite reaches a Service too.
				known = !apierrors.IsNotFound(a.client.Get(ctx, key, &v1alpha1.Function{})) || a.client.Get(ctx, key, &corev1.Service{}) == nil
				there[r.Function] = known
			}
			if !known {
				warnings = append(warnings, fmt.Sprintf("site %s: %s leads to the function %s, which %s doesn't have",
					s.parts[0].Name, cmp.Or(r.Source, r.Regex), r.Function, a.namespace))
			}
		}
	}
	return warnings
}

func (r *deployReport) print(w io.Writer, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "\nPART\tSTATE\tDETAIL")
	changed := 0
	for _, p := range r.Parts {
		state := p.State
		if state == partChanged {
			changed++
			if r.DryRun {
				state = "would change"
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", strings.TrimSpace(p.Kind+" "+p.Name), state, onOneLine(p.Message))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	var err error
	for i, text := range r.Warnings {
		if i == 0 {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintln(w, "warning:", onOneLine(text))
	}
	switch {
	case r.DryRun && changed == 0:
		_, err = fmt.Fprintf(w, "\n%s-%s has all of this already\n", r.Project, r.Environment)
	case r.Live && changed == 0:
		_, err = fmt.Fprintf(w, "\nNothing changed: %s-%s runs all of this already\n", r.Project, r.Environment)
	case r.Live:
		_, err = fmt.Fprintf(w, "\n%s-%s runs all of this now\n", r.Project, r.Environment)
	}
	return err
}
