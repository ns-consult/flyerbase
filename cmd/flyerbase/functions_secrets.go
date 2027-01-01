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
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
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
For an app on the hosted Flyerbase, in its folder:
  -hosted             even if there is a flyerbase.yaml here
  -env beta|prod      only there (default: beta for set, both for destroy; the page that asks can change it)
  -url URL            another address of it
set and destroy then wait until somebody of the app's team says yes in the browser. Nobody can read
a value back there, so access isn't there, and neither is prune.
destroy, prune:
  -force              don't ask`

// secretsCmd works on the secrets of one codebase.
type secretsCmd struct {
	*fnsecrets.Store
	in       io.Reader
	out, err io.Writer
	force    bool
}

func functionsSecretsCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("functions secrets", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, functionsSecretsUsage) }
	s := &secretsCmd{Store: &fnsecrets.Store{}, in: stdin, out: stdout, err: stderr}
	project := fs.String("project", "", "")
	env := fs.String("env", "", "")
	fs.StringVar(&s.Namespace, "namespace", "", "")
	fs.StringVar(&s.Codebase, "codebase", "", "")
	fs.BoolVar(&s.force, "force", false, "")
	kubeContext := fs.String("context", "", "")
	dataFile := fs.String("data-file", "", "")
	format := fs.String("format", "", "")
	hosted := fs.Bool("hosted", false, "")
	address := fs.String("url", "", "")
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
	own := s.Codebase != "" || s.Namespace != "" || *project != "" || *kubeContext != ""
	if *hosted || *address != "" || (!own && isCloudFolder(".")) {
		if own {
			return errors.New("-project, -namespace, -codebase and -context are for an environment of your own, not for a hosted app")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return (&cloudSecrets{hostedApp(".", *address, stdout), 2 * time.Second}).run(ctx, pos[0], name, *env, func() ([]byte, error) { return s.newValue(name, *dataFile, *format) })
	}
	if s.Codebase == "" {
		app, err := readAppFile("flyerbase.yaml")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || app.Functions == nil {
			return errors.New("want -codebase, since no flyerbase.yaml here names one")
		}
		s.Codebase = app.Functions.Codebase
	}
	if errs := validation.IsDNS1123Label(s.Codebase); len(errs) > 0 {
		return fmt.Errorf("-codebase %q: %s", s.Codebase, errs[0])
	}
	if s.Namespace == "" && (*project == "" || *env == "") {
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
	if s.Client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A sleeping environment has its secrets too, so this doesn't wake it.
	where := &appDeploy{client: s.Client, project: *project, env: *env, namespace: s.Namespace, dryRun: true}
	if err := where.find(ctx); err != nil {
		return err
	}
	s.Namespace = where.namespace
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

func (s *secretsCmd) say(format string, args ...any) { _, _ = fmt.Fprintf(s.out, format+"\n", args...) }

func (s *secretsCmd) set(ctx context.Context, name, file, format string) error {
	if err := fnsecrets.CheckName(name); err != nil { // before it asks for the value
		return err
	}
	value, err := s.newValue(name, file, format)
	if err != nil {
		return err
	}
	done, err := s.Set(ctx, name, value)
	secret := fnsecrets.SecretOf(s.Codebase)
	switch {
	case done == nil:
		return err
	case done.Saved:
		s.say("%s: saved in %s of %s", name, secret, s.Namespace)
	default:
		s.say("%s: has this value already", name)
	}
	if len(done.Restarted) > 0 {
		s.say("starting again with it: %s", strings.Join(done.Restarted, ", "))
	}
	if err != nil {
		return fmt.Errorf("the value is saved, but a function may go on with the old one: %w; run the same command again", err)
	}
	if len(done.Users) == 0 {
		s.say("no function uses it yet. To give it to one, add this to the function's spec.env:\n"+
			"  - name: %s\n    valueFrom: {secretKeyRef: {name: %s, key: %s}}", name, secret, name)
	}
	return nil
}

// newValue reads a value and checks it against its format.
func (s *secretsCmd) newValue(name, file, format string) ([]byte, error) {
	if format == "" && filepath.Ext(file) == ".json" {
		format = "json"
	}
	if format != "" && format != "json" {
		return nil, fmt.Errorf("-format %s: only json is known", format)
	}
	value, err := s.value(name, file)
	if err == nil && format == "json" && !json.Valid(value) {
		err = errors.New("the value isn't JSON")
	}
	return value, err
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
	return fmt.Errorf("%s in %s has no %s", fnsecrets.SecretOf(s.Codebase), s.Namespace, name)
}

func (s *secretsCmd) access(ctx context.Context, name string) error {
	secret, err := s.Read(ctx)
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
	secret, err := s.Read(ctx)
	if err != nil {
		return err
	}
	users, err := s.Users(ctx)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for k := range secret.Data {
		names[k] = true
	}
	for k := range users { // what a function wants and nobody has set
		names[k] = true
	}
	if name != "" {
		if !names[name] {
			return s.missing(name)
		}
		names = map[string]bool{name: true}
	}
	if len(names) == 0 {
		s.say("the codebase %s has no secrets in %s", s.Codebase, s.Namespace)
		return nil
	}
	times := fnsecrets.Times(secret)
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
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", k, at, cmp.Or(strings.Join(users[k], ", "), "nothing"))
	}
	return w.Flush()
}

func (s *secretsCmd) destroy(ctx context.Context, name string) error {
	secret, err := s.Read(ctx)
	if err != nil {
		return err
	}
	if _, ok := secret.Data[name]; !ok {
		return s.missing(name)
	}
	users, err := s.Users(ctx)
	if err != nil {
		return err
	}
	question := fmt.Sprintf("Delete %s of %s for good?", name, s.Namespace)
	if by := users[name]; len(by) > 0 {
		question = fmt.Sprintf("%s is used by %s, which won't start without it. Delete it for good?", name, strings.Join(by, ", "))
	}
	return s.remove(ctx, question, []string{name}, nil)
}

func (s *secretsCmd) prune(ctx context.Context) error {
	secret, err := s.Read(ctx)
	if err != nil {
		return err
	}
	users, err := s.Users(ctx)
	if err != nil {
		return err
	}
	var going []string
	for _, k := range slices.Sorted(maps.Keys(secret.Data)) {
		if len(users[k]) == 0 {
			going = append(going, k)
		}
	}
	if len(going) == 0 {
		s.say("nothing to delete: every secret is used")
		return nil
	}
	return s.remove(ctx, fmt.Sprintf("No function or job of %s uses %s. Delete for good?", s.Namespace, strings.Join(going, ", ")), going,
		func() (map[string][]string, error) {
			u, err := s.Users(ctx)
			if err != nil {
				return nil, err
			}
			return u, nil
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
	if err := s.Delete(ctx, names...); err != nil {
		return err
	}
	for _, k := range names {
		s.say("%s: deleted", k)
	}
	return nil
}
