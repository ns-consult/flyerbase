package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dotenv"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/localfn"
)

const (
	// codebaseLabel names the codebase that a Function was deployed from.
	codebaseLabel = fnsecrets.CodebaseLabel
	// exportAnnotation is the name that a Firebase codebase exports a function
	// under. migrate/firebase-bridge/src/codebase.ts writes it.
	exportAnnotation = "flyerbase.dev/export"
)

// deployment makes the Functions of one codebase in a namespace what the files say.
type deployment struct {
	client              client.Client
	out                 io.Writer
	namespace, codebase string
	only                []string // names of Functions or exports; empty is all
	envFiles            []string
	prune, takeOver     bool
	dryRun              bool
	wait, poll          time.Duration
	// note is told what becomes of each function, for a report.
	note func(name, state, message string)
}

// functionsDeployCmd is flyerbase functions deploy.
func functionsDeployCmd(args []string, usage func(), stdout io.Writer) error {
	flags := flag.NewFlagSet("functions deploy", flag.ContinueOnError)
	flags.Usage = usage
	d := deployment{out: stdout, poll: time.Second}
	flags.StringVar(&d.namespace, "namespace", "", "namespace of the environment")
	flags.StringVar(&d.codebase, "codebase", "", "name of the codebase")
	kubeContext := flags.String("context", "", "kubeconfig context")
	only := flags.String("only", "", "only these functions, with commas between them")
	flags.Var((*repeated)(&d.envFiles), "env-file", "file with variables for every function; may be repeated, and a later one wins")
	flags.BoolVar(&d.prune, "prune", false, "delete the codebase's Functions that the files don't have")
	flags.BoolVar(&d.takeOver, "take-over", false, "change Functions of another codebase or of none")
	flags.BoolVar(&d.dryRun, "dry-run", false, "only say what would change")
	flags.DurationVar(&d.wait, "wait", 5*time.Minute, "how long to wait until the functions are ready")
	var paths []string
	for {
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() == 0 {
			break
		}
		paths = append(paths, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if d.namespace == "" || d.codebase == "" || len(paths) == 0 {
		return errors.New("want -namespace, -codebase and the files or directories that the Function resources are in")
	}
	if errs := validation.IsDNS1123Label(d.codebase); len(errs) > 0 {
		return fmt.Errorf("-codebase %q: %s", d.codebase, errs[0])
	}
	if *only != "" {
		d.only = strings.Split(*only, ",")
	}
	fns, err := d.read(paths)
	if err != nil {
		return err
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
	if d.client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	return d.run(context.Background(), fns)
}

// read gives the Functions to deploy, by their names.
func (d *deployment) read(paths []string) ([]*v1alpha1.Function, error) {
	if d.prune && len(d.only) > 0 {
		return nil, errors.New("-prune looks at the whole codebase, so it can't be used with -only")
	}
	files, err := localfn.Files(paths)
	if err != nil {
		return nil, err
	}
	in := map[string]string{}
	left := map[string]bool{} // of -only
	for _, name := range d.only {
		left[name] = true
	}
	var out []*v1alpha1.Function
	for _, file := range files {
		fns, err := localfn.Read(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", onOneLine(file), err)
		}
		for _, fn := range fns {
			wrong := func(err error) error { return fmt.Errorf("%s: function %q: %w", onOneLine(file), fn.Name, err) }
			if other, twice := in[fn.Name]; twice {
				return nil, wrong(fmt.Errorf("it is in %s too", onOneLine(other)))
			}
			in[fn.Name] = file
			if fn.Namespace != "" && fn.Namespace != d.namespace {
				return nil, wrong(fmt.Errorf("its file puts it in the namespace %q, not in %q", fn.Namespace, d.namespace))
			}
			if of := fn.Labels[codebaseLabel]; of != "" && of != d.codebase {
				return nil, wrong(fmt.Errorf("its file says that it is of the codebase %q", of))
			}
			// The cluster knows the project; the rules are the same for each.
			if _, err := localfn.Trigger("demo", "dev", fn, ""); err != nil {
				return nil, wrong(err)
			}
			fn.Status = v1alpha1.FunctionStatus{}
			export := fn.Annotations[exportAnnotation]
			if len(d.only) > 0 && !slices.Contains(d.only, fn.Name) && (export == "" || !slices.Contains(d.only, export)) {
				continue
			}
			delete(left, fn.Name)
			delete(left, export)
			fn.Namespace = d.namespace
			if fn.Labels == nil {
				fn.Labels = map[string]string{}
			}
			fn.Labels[codebaseLabel] = d.codebase
			out = append(out, fn)
		}
	}
	if len(left) > 0 {
		return nil, fmt.Errorf("-only names functions that the files don't have: %s", strings.Join(slices.Sorted(maps.Keys(left)), ", "))
	}
	if len(out) == 0 {
		return nil, errors.New("the files have no Function")
	}
	if err := d.addEnv(out); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b *v1alpha1.Function) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// addEnv gives each function the variables of the env files. What a function's own
// file says about a variable stays.
func (d *deployment) addEnv(fns []*v1alpha1.Function) error {
	vars, err := dotenv.Files(d.envFiles...)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if functions.Reserved(name) {
			return fmt.Errorf("%s: %s is set by the platform in every function", strings.Join(d.envFiles, ", "), name)
		}
		for _, fn := range fns {
			if !slices.ContainsFunc(fn.Spec.Env, func(e corev1.EnvVar) bool { return e.Name == name }) {
				fn.Spec.Env = append(fn.Spec.Env, corev1.EnvVar{Name: name, Value: vars[name]})
			}
		}
	}
	return nil
}

// unset are the functions' secrets that the namespace doesn't have, by function: such a
// function would never start. Without the right to read Secrets, nobody can say.
func (d *deployment) unset(ctx context.Context, fns []*v1alpha1.Function) (map[string]error, error) {
	secrets := map[string]*corev1.Secret{}
	out := map[string]error{}
	for _, fn := range fns {
		for _, e := range fn.Spec.Env {
			ref := fnsecrets.Ref(e)
			if ref == nil || (ref.Optional != nil && *ref.Optional) {
				continue
			}
			secret, looked := secrets[ref.Name]
			if !looked {
				secret = &corev1.Secret{}
				err := d.client.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: ref.Name}, secret)
				if apierrors.IsForbidden(err) {
					secret = nil
				} else if client.IgnoreNotFound(err) != nil {
					return nil, err
				}
				secrets[ref.Name] = secret
			}
			if secret == nil {
				continue
			}
			if _, ok := secret.Data[ref.Key]; !ok {
				err := fmt.Errorf("the Secret %s has no %s", ref.Name, ref.Key)
				if codebase, ours := strings.CutSuffix(ref.Name, fnsecrets.SecretOf("")); ours {
					err = fmt.Errorf("the secret %s isn't set: flyerbase functions secrets set %s -namespace %s -codebase %s", ref.Key, ref.Key, d.namespace, codebase)
				}
				out[fn.Name] = errors.Join(out[fn.Name], err)
			}
		}
	}
	return out, nil
}

// run asks the cluster about every change first, so that it makes none if one
// of them would be refused.
func (d *deployment) run(ctx context.Context, fns []*v1alpha1.Function) error {
	p, err := d.plan(ctx, fns)
	if err != nil {
		return err
	}
	return d.carryOut(ctx, fns, p)
}

// deployPlan is what a deployment would do.
type deployPlan struct {
	change map[string]string // by the function's name
	extra  []*v1alpha1.Function
}

func (d *deployment) plan(ctx context.Context, fns []*v1alpha1.Function) (*deployPlan, error) {
	var there v1alpha1.FunctionList
	if err := d.client.List(ctx, &there, client.InNamespace(d.namespace)); err != nil {
		return nil, err
	}
	now := map[string]*v1alpha1.Function{}
	for i := range there.Items {
		now[there.Items[i].Name] = &there.Items[i]
	}
	change := map[string]string{}
	var refused []error
	refuse := func(fn *v1alpha1.Function, err error) {
		refused = append(refused, fmt.Errorf("%s: %w", fn.Name, err))
		d.tell(fn.Name, partFailed, err.Error())
	}
	unset, err := d.unset(ctx, fns)
	if err != nil {
		return nil, err
	}
	for _, fn := range fns {
		if err := unset[fn.Name]; err != nil {
			refuse(fn, err)
			continue
		}
		old := now[fn.Name]
		if old != nil && old.Labels[codebaseLabel] != d.codebase && !d.takeOver {
			of := "isn't of a codebase"
			if other := old.Labels[codebaseLabel]; other != "" {
				of = fmt.Sprintf("is of the codebase %q", other)
			}
			refuse(fn, fmt.Errorf("it is in the namespace already and %s: -take-over changes it all the same", of))
			continue
		}
		what, err := d.apply(ctx, fn, true)
		if err != nil {
			refuse(fn, err)
		}
		change[fn.Name] = what
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("nothing is changed: %w", errors.Join(refused...))
	}
	inFiles := map[string]bool{}
	for _, fn := range fns {
		inFiles[fn.Name] = true
	}
	var extra []*v1alpha1.Function
	if len(d.only) == 0 {
		for i := range there.Items {
			if fn := &there.Items[i]; fn.Labels[codebaseLabel] == d.codebase && !inFiles[fn.Name] {
				extra = append(extra, fn)
			}
		}
	}

	return &deployPlan{change: change, extra: extra}, nil
}

func (d *deployment) carryOut(ctx context.Context, fns []*v1alpha1.Function, p *deployPlan) error {
	would := ""
	if d.dryRun {
		would = "would be "
	}
	for _, fn := range fns {
		what := p.change[fn.Name]
		if !d.dryRun {
			var err error
			if what, err = d.apply(ctx, fn, false); err != nil {
				d.tell(fn.Name, partFailed, err.Error())
				return fmt.Errorf("%s: %w", fn.Name, err)
			}
		}
		if what == "unchanged" {
			d.tell(fn.Name, partUnchanged, "")
			d.say("%s: unchanged\n", fn.Name)
		} else {
			d.tell(fn.Name, partChanged, would+what)
			d.say("%s: %s%s\n", fn.Name, would, what)
		}
	}
	for _, fn := range p.extra {
		if !d.prune {
			d.say("%s: not in the files, left as it is (-prune deletes it)\n", fn.Name)
			continue
		}
		if !d.dryRun {
			// Only the one that was looked at, not one that somebody made since.
			err := d.client.Delete(ctx, fn, client.Preconditions{UID: &fn.UID, ResourceVersion: &fn.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				d.tell(fn.Name, partFailed, err.Error())
				return fmt.Errorf("%s: %w", fn.Name, err)
			}
		}
		d.tell(fn.Name, partChanged, would+"deleted")
		d.say("%s: %sdeleted\n", fn.Name, would)
	}
	if d.dryRun || d.wait <= 0 {
		return nil
	}
	return d.ready(ctx, fns)
}

// apply makes the Function on the cluster what the file says, and says what that
// was. Labels and annotations that others put on it stay.
func (d *deployment) apply(ctx context.Context, fn *v1alpha1.Function, dry bool) (string, error) {
	var create []client.CreateOption
	if dry {
		create = append(create, client.DryRunAll)
	}
	what := ""
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var old v1alpha1.Function
		err := d.client.Get(ctx, client.ObjectKeyFromObject(fn), &old)
		if apierrors.IsNotFound(err) {
			what = "created"
			return d.client.Create(ctx, fn.DeepCopy(), create...)
		}
		if err != nil {
			return err
		}
		if of := old.Labels[codebaseLabel]; of != d.codebase && !d.takeOver {
			return fmt.Errorf("somebody else deployed it just now, from the codebase %q", of)
		}
		want := old.DeepCopy()
		want.Spec = *fn.Spec.DeepCopy()
		want.Labels = merged(old.Labels, fn.Labels)
		want.Annotations = merged(old.Annotations, fn.Annotations)
		// The cluster fills in its defaults, so it has to say whether that is a change.
		would := want.DeepCopy()
		if err := d.client.Update(ctx, would, client.DryRunAll); err != nil {
			return err
		}
		if equality.Semantic.DeepEqual(old.Spec, would.Spec) && maps.Equal(old.Labels, would.Labels) && maps.Equal(old.Annotations, would.Annotations) {
			what = "unchanged"
			return nil
		}
		what = "changed"
		if dry {
			return nil
		}
		return d.client.Update(ctx, want)
	})
	return what, err
}

func merged(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, b)
	return out
}

// ready waits until the controller says of each Function, as it is now, that it is ready.
func (d *deployment) ready(ctx context.Context, fns []*v1alpha1.Function) error {
	// A question may take a little longer: the client refuses one right away that would have
	// to wait for its turn past its deadline, and that isn't what there is to say here.
	asks, done := context.WithTimeout(ctx, d.wait+10*time.Second)
	defer done()
	ctx, cancel := context.WithTimeout(ctx, d.wait)
	defer cancel()
	waiting := map[string]string{} // and why
	for _, fn := range fns {
		waiting[fn.Name] = "the function controller has said nothing about it yet"
	}
	for {
		for _, name := range slices.Sorted(maps.Keys(waiting)) {
			var fn v1alpha1.Function
			err := d.client.Get(asks, client.ObjectKey{Namespace: d.namespace, Name: name}, &fn)
			if err != nil && ctx.Err() != nil {
				break
			}
			if err != nil {
				d.tell(name, partFailed, err.Error())
				return fmt.Errorf("%s: %w", name, err)
			}
			cond := meta.FindStatusCondition(fn.Status.Conditions, "Ready")
			switch {
			case cond == nil || cond.ObservedGeneration != fn.Generation:
			case cond.Status == "True":
				d.say("%s: ready\n", name)
				delete(waiting, name)
			default:
				waiting[name] = strings.TrimSuffix(cond.Reason+": "+cond.Message, ": ")
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			var why []string
			for _, name := range slices.Sorted(maps.Keys(waiting)) {
				d.tell(name, partFailed, fmt.Sprintf("deployed, but not ready after %s: %s", d.wait, onOneLine(waiting[name])))
				why = append(why, fmt.Sprintf("\n  %s: %s", name, onOneLine(waiting[name])))
			}
			return fmt.Errorf("deployed, but not ready after %s:%s", d.wait, strings.Join(why, ""))
		case <-time.After(d.poll):
		}
	}
}

func (d *deployment) tell(name, state, message string) {
	if d.note != nil {
		d.note(name, state, message)
	}
}

func (d *deployment) say(format string, args ...any) { _, _ = fmt.Fprintf(d.out, format, args...) }
