package environments

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"

	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	chart "github.com/ns-consult/flyerbase/deploy/charts/flyerbase-env"
	"github.com/ns-consult/flyerbase/internal/front"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/remount"
	"github.com/ns-consult/flyerbase/internal/rules"
)

const (
	// RulesConfigMap holds an environment's rules, for the chart's
	// rules.existingConfigMap.
	RulesConfigMap = "flyerbase-project-rules"
	// IndexesConfigMap holds the index file of an environment that
	// flyerbase projects create made, for data.indexesConfigMap.
	IndexesConfigMap = "flyerbase-project-indexes"
	// SigningKeySecret holds the key of its tokens, for auth.keysSecret.
	SigningKeySecret = "flyerbase-auth-keys" //nolint:gosec // a name

	appLabel = "flyerbase.dev/app"
	appOwner = "flyerbase-environments"
)

// appKinds is all that an app may consist of. The controller has rights to
// nothing else, so values that switch on more are refused.
var appKinds = []schema.GroupVersionKind{
	{Version: "v1", Kind: "ConfigMap"},
	{Version: "v1", Kind: "Service"},
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"},
}

var (
	collectionPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+(/\*/[a-zA-Z0-9_-]+)*$`)
	typePattern       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(::[a-zA-Z_][a-zA-Z0-9_]*)*$`)
)

// Apps runs the flyerbase-env chart in each environment that has a spec.app,
// so nobody needs Helm, or access to the cluster, to make one.
type Apps struct {
	client.Client
	// Values are the operator's, over the chart's minimal profile.
	// {project}, {env} and {label}, the environment's name at the front,
	// stand for the environment's own.
	Values string
	// FunctionsImage runs the functions in spec.app. Empty takes the one whose
	// digest is in Values, beside those of the services. Without either, an app
	// that has functions is refused.
	FunctionsImage string
	// FunctionRuntime is the RuntimeClass that they run in.
	FunctionRuntime string

	chart   *chartv2.Chart
	minimal map[string]any
}

// SetupWithManager registers the controller.
func (a *Apps) SetupWithManager(mgr ctrl.Manager) error {
	if err := a.load(); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("environment-app").For(&v1alpha1.Environment{}).Complete(a)
}

// load reads the chart that this program was built with.
func (a *Apps) load() error {
	var files []*archive.BufferedFile
	err := fs.WalkDir(chart.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(chart.FS, p)
		files = append(files, &archive.BufferedFile{Name: p, Data: b})
		return err
	})
	if err != nil {
		return err
	}
	if a.chart, err = loader.LoadFiles(files); err != nil {
		return fmt.Errorf("chart: %w", err)
	}
	minimal, err := fs.ReadFile(chart.FS, "values-minimal.yaml")
	if err != nil {
		return err
	}
	if err := sigsyaml.Unmarshal(minimal, &a.minimal); err != nil {
		return err
	}
	if a.FunctionsImage == "" {
		if a.FunctionsImage, err = a.functionsImage(); err != nil {
			return fmt.Errorf("app values: %w", err)
		}
	}
	// The operator's mistakes show at the start, not with the first app.
	env := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{Project: "example", Environment: "prod", App: &v1alpha1.EnvironmentApp{}},
		Status: v1alpha1.EnvironmentStatus{PostgresSecret: PostgresSecret}}
	if _, err := a.render(env); err != nil {
		return fmt.Errorf("app values: %w", err)
	}
	return nil
}

// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=create;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps,verbs=get;list;create;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;create;patch;delete

// Reconcile implements reconcile.Reconciler.
func (a *Apps) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env v1alpha1.Environment
	if err := a.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if env.Spec.App == nil || !env.DeletionTimestamp.IsZero() || !meta.IsStatusConditionTrue(env.Status.Conditions, "Ready") {
		return ctrl.Result{}, nil
	}
	old := env.DeepCopy()
	cond := metav1.Condition{Type: v1alpha1.ConditionInstalled, Status: metav1.ConditionTrue, Reason: "Installed",
		Message: "the app runs as spec.app says", ObservedGeneration: env.Generation}
	err := a.install(ctx, &env)
	var nr notReady
	switch {
	case errors.As(err, &nr):
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, nr.reason, nr.msg
		err = nil // until spec.app changes
	case err != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, "Error", err.Error()
	}
	meta.SetStatusCondition(&env.Status.Conditions, cond)
	if uerr := patchStatus(ctx, a.Client, &env, old); uerr != nil {
		return ctrl.Result{}, uerr
	}
	return ctrl.Result{}, err
}

func (a *Apps) install(ctx context.Context, env *v1alpha1.Environment) error {
	if err := checkRules(env.Spec.App.Rules); err != nil {
		return notReady{"InvalidRules", err.Error()}
	}
	for collection, t := range env.Spec.App.Types {
		if !collectionPattern.MatchString(collection) || !typePattern.MatchString(t) {
			return notReady{"InvalidTypes", fmt.Sprintf("types: %q: %q is no collection with a Cedar entity type", collection, t)}
		}
	}
	if err := checkIndexes(env.Spec.App.Indexes); err != nil {
		return notReady{"InvalidIndexes", err.Error()}
	}
	if err := a.checkFunctions(ctx, env); err != nil {
		return err
	}
	objects, err := a.render(env)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(objects)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	revision := hex.EncodeToString(sum[:8])
	if env.Status.App == revision {
		return nil
	}
	ns := env.Status.Namespace
	if err := EnsureSigningKey(ctx, a.Client, ns); err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, o := range objects {
		if err := a.Apply(ctx, client.ApplyConfigurationFromUnstructured(o), client.FieldOwner(appOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("%s %s: %w", o.GetKind(), o.GetName(), err)
		}
		keep[o.GetKind()+"/"+o.GetName()] = true
	}
	for _, kind := range appKinds {
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err := a.List(ctx, &list, client.InNamespace(ns), client.MatchingLabels{appLabel: "true"}); err != nil {
			return err
		}
		for i := range list.Items {
			if o := &list.Items[i]; !keep[kind.Kind+"/"+o.GetName()] {
				if err := a.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
					return err
				}
			}
		}
	}
	remount.Pods(ctx, a.Client, ns, "flyerbase-rules", revision)
	env.Status.App = revision
	return nil
}

// render gives the objects of an environment's app.
func (a *Apps) render(env *v1alpha1.Environment) ([]*unstructured.Unstructured, error) {
	project, name := env.Spec.Project, env.Spec.Environment
	text := strings.NewReplacer("{project}", project, "{env}", name, "{label}", front.Label(project, name)).Replace(a.Values)
	var values map[string]any
	if err := sigsyaml.Unmarshal([]byte(text), &values); err != nil {
		return nil, err
	}
	types := map[string]any{}
	for collection, t := range env.Spec.App.Types {
		types[collection] = t
	}
	// Last, so that no value moves the app to another project's identity.
	own := map[string]any{
		"project": project, "env": name,
		"nats":  map[string]any{"nkeySecret": SeedSecret, "replicas": env.Status.NATSReplicas},
		"auth":  map[string]any{"keysSecret": SigningKeySecret},
		"rules": map[string]any{"existingConfigMap": RulesConfigMap},
		"data":  map[string]any{"types": types, "indexes": env.Spec.App.Indexes},
	}
	if env.Status.PostgresSecret == "" {
		return nil, notReady{"NoDatabase", "apps need the shared Postgres server (-shared-postgres)"}
	}
	own["postgres"] = map[string]any{"create": false, "existingSecret": env.Status.PostgresSecret,
		"tls": map[string]any{"caSecret": env.Status.PostgresCASecret}}
	// An app whose schema has files gets the service for them, where they need no bucket.
	if files, _ := values["storage"].(map[string]any); files["store"] == "nats" {
		own["storage"] = map[string]any{"enabled": hasFiles(env.Spec.App.Rules), "replicas": 1}
	}
	merged := loader.MergeMaps(loader.MergeMaps(a.minimal, values), own)
	ns := env.Status.Namespace
	vals, err := util.ToRenderValues(a.chart, merged, common.ReleaseOptions{Name: env.Name, Namespace: ns, Revision: 1, IsInstall: true}, nil)
	if err != nil {
		return nil, err
	}
	files, err := engine.Render(a.chart, vals)
	if err != nil {
		return nil, err
	}

	rulesMap := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": RulesConfigMap}, "data": stringMap(withConsole(env.Spec.App))}}
	out := []*unstructured.Unstructured{rulesMap}
	if env.Spec.App.Functions != nil {
		auth, _ := merged["auth"].(map[string]any)
		fns, err := a.functions(env, auth)
		if err != nil {
			return nil, err
		}
		out = append(out, fns...)
	}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if strings.HasSuffix(file, "NOTES.txt") {
			continue
		}
		dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(files[file])), 4096)
		for {
			o := &unstructured.Unstructured{}
			if err := dec.Decode(&o.Object); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if len(o.Object) == 0 {
				continue
			}
			if !slices.Contains(appKinds, o.GroupVersionKind()) {
				return nil, fmt.Errorf("%s has a %s, which an app can't have", file, o.GetKind())
			}
			if o.GetKind() == "Deployment" {
				// The Sleeper's, who stops an environment that nobody uses.
				unstructured.RemoveNestedField(o.Object, "spec", "replicas")
			}
			out = append(out, o)
		}
	}
	for _, o := range out {
		o.SetNamespace(ns)
		labels := o.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[appLabel] = "true"
		labels["app.kubernetes.io/managed-by"] = appOwner
		o.SetLabels(labels)
	}
	return out, nil
}

var filesPattern = regexp.MustCompile(`(?m)^\s*entity\s+StorageObject\b`)

// hasFiles says whether the schema among the rules declares what a stored file is, without
// which the rules allow nobody any file.
func hasFiles(rules map[string]string) bool {
	for name, text := range rules {
		if strings.HasSuffix(name, ".cedarschema") && filesPattern.MatchString(text) {
			return true
		}
	}
	return false
}

func stringMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// maxIndexes is how many indexes one app may have on the server that all share.
const maxIndexes = 100

// checkIndexes reads the indexes as the data service will, which doesn't start
// with a file that it can't read.
func checkIndexes(text string) error {
	if text == "" {
		return nil
	}
	c, err := query.ParseIndexConfig(strings.NewReader(text))
	if err != nil {
		return fmt.Errorf("spec.app.indexes: %w", err)
	}
	if n := len(c.All()); n > maxIndexes {
		return fmt.Errorf("spec.app.indexes has %d indexes, and an app may have %d", n, maxIndexes)
	}
	return nil
}

// checkRules loads the rules as the rules service will.
func checkRules(files map[string]string) error {
	sources := make(map[string][]byte, len(files))
	total := 0
	for name, text := range files {
		if total += len(text); total > maxRules {
			return fmt.Errorf("the rules have more than %d KiB", maxRules>>10)
		}
		if longestStatement(text) > maxStatement {
			return fmt.Errorf("%s has a statement of more than %d KiB: split it into several", name, maxStatement>>10)
		}
		sources[name] = []byte(text)
	}
	_, err := rules.LoadFiles("spec.app.rules", sources)
	return err
}

// ConsoleRule is the name of the rule that spec.app.console adds.
const ConsoleRule = "flyerbase-console.cedar"

const consoleRule = `// For the Data page of the console that the app's owner opens. Flyerbase put this here
// (spec.app.console), and it is none of the app's own rules.
@id("flyerbase-console")
permit (principal is Workload, action, resource)
when { principal.roles.contains("admin") };
`

// withConsole are the app's rules, with the console's where they ask for it and can have it.
func withConsole(app *v1alpha1.EnvironmentApp) map[string]string {
	if !app.Console {
		return app.Rules
	}
	with := maps.Clone(app.Rules)
	if with == nil {
		with = map[string]string{}
	}
	with[ConsoleRule] = consoleRule
	if checkRules(with) != nil {
		return app.Rules
	}
	return with
}

// One controller parses everybody's rules, and the parser's memory grows with how
// deep an expression nests: 200 KB of brackets took 300 MB. How deep it can get is
// bounded by how long a statement is.
const (
	maxRules     = 256 << 10
	maxStatement = 32 << 10
)

// longestStatement is the length of the longest part between two semicolons, not
// counting those in strings and comments.
func longestStatement(text string) int {
	longest, start := 0, 0
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == ';':
			longest, start = max(longest, i-start), i+1
		case text[i] == '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case strings.HasPrefix(text[i:], "//"):
			for i < len(text) && text[i] != '\n' && text[i] != '\r' {
				i++
			}
		}
	}
	return max(longest, len(text)-start)
}

// EnsureSigningKey makes the key that signs an environment's tokens. It never
// replaces one: that would sign everyone out.
func EnsureSigningKey(ctx context.Context, c client.Client, ns string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return err
	}
	return client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: SigningKeySecret},
		Data: map[string][]byte{"key.pem": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})}}))
}

// patchStatus writes what changed in the status, unless somebody else wrote it
// since: the next try sees that.
func patchStatus(ctx context.Context, c client.Client, env, old *v1alpha1.Environment) error {
	patch := client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})
	if raw, err := patch.Data(env); err != nil || bytes.Equal(raw, []byte("{}")) {
		return err
	}
	return client.IgnoreNotFound(c.Status().Patch(ctx, env, patch))
}
