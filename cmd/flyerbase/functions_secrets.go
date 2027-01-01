package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
)

const functionsSecretsUsage = `usage: flyerbase functions secrets <command> [flags]

  set NAME       save a value, and start the functions that use it again with it. Asks for
                 the value, or reads it from -data-file or the standard input
  access NAME    print the value
  get [NAME]     list the secrets, or one: when each was set and what uses it. No values
  destroy NAME   delete one
  prune          delete all that no function or job of the environment uses

flyerbase functions:secrets:set NAME, as with Firebase's command, is the same.

The secrets of a codebase are in the Kubernetes Secret {codebase}-secrets of the
environment's namespace, each under its own name. A function gets one with

  env:
    - name: STRIPE_KEY
      valueFrom: {secretKeyRef: {name: shop-secrets, key: STRIPE_KEY}}

which the Firebase kit writes for defineSecret (docs/functions.md#secrets).

Flags:
  -project P, -env E  the environment
  -namespace NS       its namespace, in place of those two
  -codebase NAME      the codebase (default: the one in ./flyerbase.yaml)
  -context NAME       kubeconfig context (default: the current one)
set:
  -data-file FILE     read the value from FILE, - for the standard input. One line break at
                      the end isn't taken as part of it
  -format json        refuse a value that isn't JSON (the default for a FILE that ends in .json)
destroy, prune:
  -force              don't ask`

// changedAnnotation has, as JSON, when each key of a codebase's Secret was set.
const changedAnnotation = "flyerbase.dev/secrets-changed"

var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// secretsCmd works on the secrets of one codebase.
type secretsCmd struct {
	client              client.Client
	in                  io.Reader
	out, err            io.Writer
	namespace, codebase string
	force               bool
	now                 func() time.Time
}

func functionsSecretsCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("functions secrets", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, functionsSecretsUsage) }
	s := &secretsCmd{in: stdin, out: stdout, err: stderr, now: time.Now}
	project := fs.String("project", "", "")
	env := fs.String("env", "", "")
	fs.StringVar(&s.namespace, "namespace", "", "")
	fs.StringVar(&s.codebase, "codebase", "", "")
	fs.BoolVar(&s.force, "force", false, "")
	kubeContext := fs.String("context", "", "")
	dataFile := fs.String("data-file", "", "")
	format := fs.String("format", "", "")
	var pos []string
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
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	names := map[string][2]int{"set": {1, 1}, "access": {1, 1}, "get": {0, 1}, "destroy": {1, 1}, "prune": {0, 0}} // least and most
	if len(pos) == 0 {
		fs.Usage()
		return errors.New("missing command")
	}
	n, ok := names[pos[0]]
	if !ok {
		fs.Usage()
		return fmt.Errorf("unknown command %q", pos[0])
	}
	if len(pos)-1 > n[1] && pos[0] == "set" {
		return errors.New("want only the secret's name: a value among the arguments would stay in your shell's history")
	}
	if len(pos)-1 < n[0] || len(pos)-1 > n[1] {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	name := ""
	if len(pos) > 1 {
		name = pos[1]
	}
	if s.codebase == "" {
		app, err := readAppFile("flyerbase.yaml")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || app.Functions == nil {
			return errors.New("want -codebase, since no flyerbase.yaml here names one")
		}
		s.codebase = app.Functions.Codebase
	}
	if errs := validation.IsDNS1123Label(s.codebase); len(errs) > 0 {
		return fmt.Errorf("-codebase %q: %s", s.codebase, errs[0])
	}
	if s.namespace == "" && (*project == "" || *env == "") {
		return errors.New("want -project and -env, or -namespace")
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
	if s.client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A sleeping environment has its secrets too, so this doesn't wake it.
	where := &appDeploy{client: s.client, project: *project, env: *env, namespace: s.namespace, dryRun: true}
	if err := where.find(ctx); err != nil {
		return err
	}
	s.namespace = where.namespace
	switch pos[0] {
	case "set":
		return s.set(ctx, name, *dataFile, *format)
	case "access":
		return s.access(ctx, name)
	case "get":
		return s.get(ctx, name)
	case "destroy":
		return s.destroy(ctx, name)
	default:
		return s.prune(ctx)
	}
}

// secretsOf is the name of the Secret that has a codebase's secrets.
// migrate/firebase-bridge/src/codebase.ts has the same.
func secretsOf(codebase string) string { return codebase + "-secrets" }

func (s *secretsCmd) say(format string, args ...any) { _, _ = fmt.Fprintf(s.out, format+"\n", args...) }

// read gives the codebase's Secret, an empty one without a resource version if there is none.
func (s *secretsCmd) read(ctx context.Context) (*corev1.Secret, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: secretsOf(s.codebase)}}
	return secret, client.IgnoreNotFound(s.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
}

func changedTimes(secret *corev1.Secret) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(secret.Annotations[changedAnnotation]), &out) // a hint, so a broken one is none
	return out
}

// change saves what f does to the Secret's data, unless it does nothing. A change that
// somebody else makes meanwhile stays.
func (s *secretsCmd) change(ctx context.Context, f func(data map[string][]byte, times map[string]string)) (*corev1.Secret, error) {
	var secret *corev1.Secret
	again := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	err := retry.OnError(retry.DefaultRetry, again, func() error {
		var err error
		if secret, err = s.read(ctx); err != nil {
			return err
		}
		if len(secret.OwnerReferences) > 0 {
			return fmt.Errorf("%s %s owns the Secret %s: change it there", secret.OwnerReferences[0].Kind, secret.OwnerReferences[0].Name, secret.Name)
		}
		if secret.Labels["app.kubernetes.io/managed-by"] == "Helm" {
			return fmt.Errorf("a Helm chart made the Secret %s, and its next upgrade would take a change back: change it there", secret.Name)
		}
		data, times := maps.Clone(secret.Data), changedTimes(secret)
		if data == nil {
			data = map[string][]byte{}
		}
		f(data, times)
		if maps.EqualFunc(data, secret.Data, bytes.Equal) {
			return nil
		}
		raw, err := json.Marshal(times)
		if err != nil {
			return err
		}
		secret.Data = data
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, changedAnnotation, string(raw))
		if secret.ResourceVersion != "" {
			return s.client.Update(ctx, secret)
		}
		secret.Labels = map[string]string{"app.kubernetes.io/managed-by": "flyerbase", codebaseLabel: s.codebase}
		return s.client.Create(ctx, secret)
	})
	return secret, err
}

// users are what reads each of the codebase's secrets, whichever codebase it is of itself.
type secretUsers struct {
	functions map[string][]*v1alpha1.Function
	all       map[string][]string // names for people
}

func (s *secretsCmd) users(ctx context.Context) (*secretUsers, error) {
	u := &secretUsers{functions: map[string][]*v1alpha1.Function{}, all: map[string][]string{}}
	var fns v1alpha1.FunctionList
	if err := s.client.List(ctx, &fns, client.InNamespace(s.namespace)); err != nil {
		return nil, err
	}
	for i := range fns.Items {
		fn := &fns.Items[i]
		for key := range s.keys(fn.Spec.Env) {
			u.functions[key] = append(u.functions[key], fn)
			u.all[key] = append(u.all[key], fn.Name)
		}
	}
	var jobs v1alpha1.BatchJobList
	if err := s.client.List(ctx, &jobs, client.InNamespace(s.namespace)); err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return nil, err
	}
	for i := range jobs.Items {
		for key := range s.keys(jobs.Items[i].Spec.Env) {
			u.all[key] = append(u.all[key], "job "+jobs.Items[i].Name)
		}
	}
	return u, nil
}

// keys are those of the codebase's Secret that an env reads.
func (s *secretsCmd) keys(env []corev1.EnvVar) map[string]bool {
	out := map[string]bool{}
	for _, e := range env {
		if ref := secretRef(e); ref != nil && ref.Name == secretsOf(s.codebase) {
			out[ref.Key] = true
		}
	}
	return out
}

func secretRef(e corev1.EnvVar) *corev1.SecretKeySelector {
	if e.ValueFrom == nil {
		return nil
	}
	return e.ValueFrom.SecretKeyRef
}

func (s *secretsCmd) set(ctx context.Context, name, file, format string) error {
	if !secretName.MatchString(name) {
		return fmt.Errorf("%q can't be the name of a secret: functions read it from a variable of this name, so it takes letters, digits and _, and doesn't begin with a digit", name)
	}
	if functions.Reserved(name) {
		return fmt.Errorf("%s is set by the platform in every function: take another name", name)
	}
	if format == "" && filepath.Ext(file) == ".json" {
		format = "json"
	}
	if format != "" && format != "json" {
		return fmt.Errorf("-format %s: only json is known", format)
	}
	value, err := s.value(name, file)
	if err != nil {
		return err
	}
	if format == "json" && !json.Valid(value) {
		return errors.New("the value isn't JSON")
	}
	now := s.now().UTC().Format(time.RFC3339Nano)
	saved := false
	secret, err := s.change(ctx, func(data map[string][]byte, times map[string]string) {
		old, there := data[name]
		if saved = !there || !bytes.Equal(old, value); saved {
			data[name], times[name] = value, now
		}
	})
	if err != nil {
		return err
	}
	if saved {
		s.say("%s: saved in %s of %s", name, secret.Name, s.namespace)
	} else {
		s.say("%s: has this value already", name)
	}
	users, err := s.users(ctx)
	if err != nil {
		return fmt.Errorf("the value is saved, but not which functions use it: %w", err)
	}
	// An earlier run may have saved the value and not got here.
	at := changedTimes(secret)[name]
	var again []string
	for _, fn := range users.functions[name] {
		if !older(fn.Annotations[functions.SecretsAnnotation], at) {
			continue
		}
		before := client.MergeFrom(fn.DeepCopy())
		metav1.SetMetaDataAnnotation(&fn.ObjectMeta, functions.SecretsAnnotation, at)
		if err := s.client.Patch(ctx, fn, before); err != nil {
			return fmt.Errorf("the value is saved, but %s goes on with the old one: %w; run the same command again", fn.Name, err)
		}
		again = append(again, fn.Name)
	}
	switch {
	case len(again) > 0:
		s.say("starting again with it: %s", strings.Join(again, ", "))
	case len(users.all[name]) == 0:
		s.say("no function uses it yet. To give it to one, add this to the function's spec.env:\n"+
			"  - name: %s\n    valueFrom: {secretKeyRef: {name: %s, key: %s}}", name, secret.Name, name)
	}
	return nil
}

// older says whether a time, if any, is before another.
func older(a, b string) bool {
	to, err := time.Parse(time.RFC3339Nano, b)
	if err != nil {
		return false // nobody knows when it was set
	}
	from, err := time.Parse(time.RFC3339Nano, a)
	return err != nil || from.Before(to)
}

func (s *secretsCmd) terminal() (int, bool) {
	f, ok := s.in.(*os.File)
	if !ok {
		return 0, false
	}
	return int(f.Fd()), term.IsTerminal(int(f.Fd()))
}

const maxSecret = 1 << 20 // what a Kubernetes Secret holds in all

func (s *secretsCmd) value(name, file string) ([]byte, error) {
	var b []byte
	var err error
	fd, asks := s.terminal()
	switch {
	case file != "" && file != "-":
		b, err = os.ReadFile(file) //nolint:gosec // the caller's own path
	case file == "" && asks:
		_, _ = fmt.Fprintf(s.err, "Value of %s (it won't show), then Enter: ", name)
		b, err = term.ReadPassword(fd)
		_, _ = fmt.Fprintln(s.err)
	default:
		b, err = io.ReadAll(io.LimitReader(s.in, maxSecret+1))
	}
	if err != nil {
		return nil, err
	}
	if len(b) > maxSecret {
		return nil, errors.New("the value is over 1 MiB, more than a Secret can hold")
	}
	// Editors and echo end a file with one, and a key with it in a header is refused.
	if cut, ok := bytes.CutSuffix(b, []byte("\n")); ok {
		b = bytes.TrimSuffix(cut, []byte("\r"))
	}
	if len(b) == 0 {
		return nil, errors.New("the value is empty")
	}
	return b, nil
}

func (s *secretsCmd) missing(name string) error {
	return fmt.Errorf("%s in %s has no %s", secretsOf(s.codebase), s.namespace, name)
}

func (s *secretsCmd) access(ctx context.Context, name string) error {
	secret, err := s.read(ctx)
	if err != nil {
		return err
	}
	v, ok := secret.Data[name]
	if !ok {
		return s.missing(name)
	}
	if f, file := s.out.(*os.File); file && term.IsTerminal(int(f.Fd())) {
		v = append(slices.Clone(v), '\n')
	}
	_, err = s.out.Write(v)
	return err
}

func (s *secretsCmd) get(ctx context.Context, name string) error {
	secret, err := s.read(ctx)
	if err != nil {
		return err
	}
	users, err := s.users(ctx)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for k := range secret.Data {
		names[k] = true
	}
	for k := range users.all { // what a function wants and nobody has set
		names[k] = true
	}
	if name != "" {
		if !names[name] {
			return s.missing(name)
		}
		names = map[string]bool{name: true}
	}
	if len(names) == 0 {
		s.say("the codebase %s has no secrets in %s", s.codebase, s.namespace)
		return nil
	}
	times := changedTimes(secret)
	w := tabwriter.NewWriter(s.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tSET\tUSED BY")
	for _, k := range slices.Sorted(maps.Keys(names)) {
		at := "MISSING"
		if _, ok := secret.Data[k]; ok {
			at = "yes"
			if t, err := time.Parse(time.RFC3339Nano, times[k]); err == nil {
				at = t.Format(time.RFC3339)
			}
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", k, at, cmp.Or(strings.Join(users.all[k], ", "), "nothing"))
	}
	return w.Flush()
}

func (s *secretsCmd) destroy(ctx context.Context, name string) error {
	secret, err := s.read(ctx)
	if err != nil {
		return err
	}
	if _, ok := secret.Data[name]; !ok {
		return s.missing(name)
	}
	users, err := s.users(ctx)
	if err != nil {
		return err
	}
	question := fmt.Sprintf("Delete %s of %s for good?", name, s.namespace)
	if by := users.all[name]; len(by) > 0 {
		question = fmt.Sprintf("%s is used by %s, which won't start without it. Delete it for good?", name, strings.Join(by, ", "))
	}
	return s.remove(ctx, question, []string{name}, nil)
}

func (s *secretsCmd) prune(ctx context.Context) error {
	secret, err := s.read(ctx)
	if err != nil {
		return err
	}
	users, err := s.users(ctx)
	if err != nil {
		return err
	}
	var going []string
	for _, k := range slices.Sorted(maps.Keys(secret.Data)) {
		if len(users.all[k]) == 0 {
			going = append(going, k)
		}
	}
	if len(going) == 0 {
		s.say("nothing to delete: every secret is used")
		return nil
	}
	return s.remove(ctx, fmt.Sprintf("No function or job of %s uses %s. Delete for good?", s.namespace, strings.Join(going, ", ")), going,
		func() (map[string][]string, error) {
			u, err := s.users(ctx)
			if err != nil {
				return nil, err
			}
			return u.all, nil
		})
}

// remove deletes the names after a yes. used, if any, is asked again after it, since the
// answer may have taken a while.
func (s *secretsCmd) remove(ctx context.Context, question string, names []string, used func() (map[string][]string, error)) error {
	if !s.force {
		if _, asks := s.terminal(); !asks {
			return fmt.Errorf("%s There is nobody to ask here: -force goes ahead", question)
		}
		_, _ = fmt.Fprintf(s.err, "%s [y/N] ", question)
		line, _ := bufio.NewReader(s.in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return errors.New("nothing is deleted")
		}
	}
	if used != nil {
		now, err := used()
		if err != nil {
			return err
		}
		names = slices.DeleteFunc(names, func(k string) bool { return len(now[k]) > 0 })
	}
	if _, err := s.change(ctx, func(data map[string][]byte, times map[string]string) {
		for _, k := range names {
			delete(data, k)
			delete(times, k)
		}
	}); err != nil {
		return err
	}
	for _, k := range names {
		s.say("%s: deleted", k)
	}
	return nil
}
