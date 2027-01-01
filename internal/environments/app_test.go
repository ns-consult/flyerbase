package environments

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/examples/problems"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// appValues are the ones that the component comes with.
func appValues(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "environments", "apps", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	appSchema = `entity User; entity Collection; entity Item in [Collection] = {title: String};
action get appliesTo {principal: [User], resource: [Item], context: {}};`
	appPolicy = `@id("read") permit (principal is User, action == Action::"get", resource is Item);`
)

func appSpec() *v1alpha1.EnvironmentApp {
	return &v1alpha1.EnvironmentApp{Rules: map[string]string{"s.cedarschema": appSchema, "r.cedar": appPolicy}, Types: map[string]string{"items": "Item"}}
}

func TestAppRender(t *testing.T) {
	load := func(values string) (*Apps, error) {
		a := &Apps{Values: values}
		return a, a.load()
	}
	a, err := load(appValues(t))
	if err != nil {
		t.Fatal(err)
	}
	env := environment("shop", "dev")
	env.Spec.App = appSpec()
	env.Status = v1alpha1.EnvironmentStatus{Namespace: "fb-shop-dev", NATSReplicas: 3, PostgresSecret: "flyerbase-postgres"}
	objects, err := a.render(env)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]string{}
	for _, o := range objects {
		if o.GetNamespace() != "fb-shop-dev" || o.GetLabels()[appLabel] != "true" {
			t.Errorf("%s %s: %s, %v", o.GetKind(), o.GetName(), o.GetNamespace(), o.GetLabels())
		}
		if o.GetKind() != "Deployment" {
			continue
		}
		raw, err := o.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		args[o.GetName()] = string(raw)
	}
	for name, wants := range map[string][]string{
		"flyerbase-hosting": {`"-hosts=shop--dev.apps.example.com=www/live"`, `"-store=nats"`, `"-project=shop"`, `"-env=dev"`, `"-replicas=3"`},
		"flyerbase-auth":    {`"-issuer=https://shop--dev.apps.example.com/auth"`},
		"flyerbase-data":    {`items=Item`, `"-issuer=https://shop--dev.apps.example.com/auth"`},
		"flyerbase-rules":   {`"name":"flyerbase-project-rules"`},
	} {
		for _, want := range wants {
			if !strings.Contains(args[name], want) {
				t.Errorf("%s lacks %s: %s", name, want, args[name])
			}
		}
		if strings.Contains(args[name], `"replicas":`) {
			t.Errorf("%s sets its replicas, which are the Sleeper's", name)
		}
	}

	// The service for files is only there for an app whose schema has files.
	if args["flyerbase-storage"] != "" {
		t.Error("an app without files has the service for them")
	}
	env.Spec.App.Rules["s.cedarschema"] += "\nentity Folder in [Folder];\nentity StorageObject in [Folder] = {path: String};"
	if objects, err = a.render(env); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range objects {
		if o.GetKind() != "Deployment" || o.GetName() != "flyerbase-storage" {
			continue
		}
		found = true
		raw, _ := o.MarshalJSON()
		for _, want := range []string{`"-store=nats"`, `"-nats-size=104857600"`, `"-max-size=10485760"`, `"-public-url=https://shop--dev.apps.example.com"`, `"-replicas=3"`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("flyerbase-storage lacks %s: %s", want, raw)
			}
		}
		if strings.Contains(string(raw), "s3") {
			t.Errorf("flyerbase-storage wants a bucket: %s", raw)
		}
	}
	if !found {
		t.Error("an app with files lacks the service for them")
	}
	env.Spec.App = appSpec()

	// The operator's values can't give an app another identity, and what the
	// controller has no rights to is refused when it starts.
	if a, err = load("project: rival\nnats: {nkeySecret: other}\n"); err != nil {
		t.Fatal(err)
	}
	if objects, err = a.render(env); err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		if raw, _ := o.MarshalJSON(); strings.Contains(string(raw), "rival") || strings.Contains(string(raw), `"other"`) {
			t.Errorf("%s has the values' project: %s", o.GetName(), raw)
		}
	}
	for name, values := range map[string]string{
		"a ServiceAccount": "sandbox: {enabled: true}\nconsole: {enabled: true}\n",
		"no YAML":          "a: [",
		"a chart's no":     "hosting: {enabled: true, store: tape, hosts: {a: www/live}}",
	} {
		if _, err := load(values); err == nil {
			t.Errorf("values with %s are taken", name)
		}
	}
}

// Ours load too, before Argo CD gives them to the controller.
func TestHostedValues(t *testing.T) {
	values, err := os.ReadFile(filepath.Join("..", "..", "deploy", "hosted", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	a := &Apps{Values: string(values)}
	if err := a.load(); err != nil {
		t.Fatal(err)
	}
}

func TestApp(t *testing.T) {
	ctx := context.Background()
	d := &Databases{Admin: testenv.Postgres(t)}
	c, _ := setup(t, d)
	name := "p" + strings.ToLower(rand.Text())[:12]
	t.Cleanup(func() { _ = d.drop(context.Background(), "fb-"+name+"-prod") })
	create(t, c, project(name))
	env := environment(name, "prod")
	env.Spec.App = appSpec()
	create(t, c, env)
	installed := func(reason string) {
		t.Helper()
		eventually(t, "Installed to be "+reason, func() bool {
			var e v1alpha1.Environment
			if err := c.Get(ctx, client.ObjectKey{Name: env.Name}, &e); err != nil {
				t.Fatal(err)
			}
			cond := meta.FindStatusCondition(e.Status.Conditions, v1alpha1.ConditionInstalled)
			return cond != nil && cond.Reason == reason && cond.ObservedGeneration == e.Generation
		})
	}
	installed("Installed")
	ns := "fb-" + env.Name
	var data appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "flyerbase-data"}, &data); err != nil {
		t.Fatal(err)
	}
	var key corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: SigningKeySecret}, &key); err != nil || len(key.Data["key.pem"]) == 0 {
		t.Errorf("signing key: %v", err)
	}

	// What an older version had goes, and what somebody else made stays.
	for _, labels := range []map[string]string{{appLabel: "true"}, nil} {
		n := "old"
		if labels == nil {
			n = "theirs"
		}
		create(t, c, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: n, Labels: labels}})
	}
	// An app that sleeps gets its new version and goes on sleeping.
	data.Spec.Replicas = ptr.To[int32](0)
	metav1.SetMetaDataAnnotation(&data.ObjectMeta, replicasAnnotation, "1")
	if err := c.Update(ctx, &data); err != nil {
		t.Fatal(err)
	}
	if err := update(c, env, func(e *v1alpha1.Environment) {
		e.Spec.Paused = true
		e.Spec.App.Types["more"] = "Item"
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new version", func() bool {
		_ = c.Get(ctx, client.ObjectKeyFromObject(&data), &data)
		return strings.Contains(strings.Join(data.Spec.Template.Spec.Containers[0].Args, " "), "more=Item")
	})
	if *data.Spec.Replicas != 0 {
		t.Errorf("the update woke it up, with %d replicas", *data.Spec.Replicas)
	}
	eventually(t, "the old object to go", func() bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "old"}, &corev1.ConfigMap{}))
	})
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "theirs"}, &corev1.ConfigMap{}); err != nil {
		t.Errorf("somebody else's: %v", err)
	}

	// Rules that don't load change nothing.
	if err := update(c, env, func(e *v1alpha1.Environment) { e.Spec.App.Rules["r.cedar"] = "permit (" }); err != nil {
		t.Fatal(err)
	}
	installed("InvalidRules")
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: RulesConfigMap}, &cm); err != nil || cm.Data["r.cedar"] != appPolicy {
		t.Errorf("the rules in use: %v, %v", cm.Data, err)
	}
	if err := update(c, env, func(e *v1alpha1.Environment) {
		e.Spec.App = appSpec()
		e.Spec.App.Types["a,b=C"] = "Item"
	}); err != nil {
		t.Fatal(err)
	}
	installed("InvalidTypes")
	for _, bad := range []map[string]string{{"../x.cedar": ""}, {"x.sh": ""}, {}} {
		if err := update(c, env, func(e *v1alpha1.Environment) { e.Spec.App.Rules = bad }); err == nil {
			t.Errorf("rules %v are taken", bad)
		}
	}
}

// One app's rules must not use up the memory of the controller of all apps.
func TestRulesSize(t *testing.T) {
	rules := func(when string) map[string]string {
		return map[string]string{"schema.cedarschema": "entity User;\nentity Item;\naction read appliesTo { principal: User, resource: Item };\n",
			"a.cedar": "permit(principal, action, resource) when { " + when + " };"}
	}
	deep := func(before, after string) string {
		return strings.Repeat(before, 40_000) + "true" + strings.Repeat(after, 40_000)
	}
	for name, when := range map[string]string{
		"brackets":            deep("(", ")"),
		"semicolon in string": deep(`(";" == ";" && `, ")"),
		"escaped quote":       deep(`("\";" == "\";" && `, ")"),
		"semicolon in note":   deep("( // ;\n", ")"),
		"slashes in a string": deep(`("//" == "//" && `, ")"),
	} {
		if err := checkRules(rules(when)); err == nil || !strings.Contains(err.Error(), "KiB") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkRules(rules("((true))")); err != nil {
		t.Error(err)
	}
	many := rules("true")
	many["b.cedar"] = strings.Repeat("permit(principal, action, resource);\n", 10_000)
	if err := checkRules(many); err == nil {
		t.Error("360 KB of rules were taken")
	}
}

// What flyerbase-boards says that a board needs is an app that this controller takes.
func TestBoardApp(t *testing.T) {
	app, err := problems.App()
	if err != nil {
		t.Fatal(err)
	}
	if len(app.Rules) > 20 || len(app.Types) > 100 || len(app.Indexes) > 100_000 || app.Indexes == "" {
		t.Errorf("%d files of rules, %d types and %d characters of indexes", len(app.Rules), len(app.Types), len(app.Indexes))
	}
	for name, text := range app.Rules {
		if len(text) > 100_000 {
			t.Errorf("%s has %d characters", name, len(text))
		}
	}
	if err := errors.Join(checkRules(app.Rules), checkIndexes(app.Indexes)); err != nil {
		t.Error(err)
	}
	if err := checkIndexes(`{"indexes": 1}`); err == nil {
		t.Error("indexes that nobody can read are taken")
	}
}

// The console's rule lets a console at everything that no forbid of the app's keeps, and
// nobody else at anything more. Rules that can't have it stay as they are.
func TestConsoleRule(t *testing.T) {
	const schema = `entity User; entity Workload = {roles: Set<String>}; entity Collection; entity Item in [Collection] = {title: String};
action get appliesTo {principal: [User, Workload], resource: [Item], context: {}};`
	app := &v1alpha1.EnvironmentApp{Rules: map[string]string{"s.cedarschema": schema, "r.cedar": appPolicy, ConsoleRule: "nonsense"}, Console: true}
	with := withConsole(app)
	if with[ConsoleRule] != consoleRule || with["r.cedar"] != appPolicy || app.Rules[ConsoleRule] != "nonsense" {
		t.Errorf("%v from %v", with, app.Rules)
	}
	if err := checkRules(with); err != nil {
		t.Error(err)
	}
	app = appSpec()
	app.Console = true
	if with := withConsole(app); len(with) != 2 {
		t.Errorf("rules without a Workload become %v", with)
	}
	app = &v1alpha1.EnvironmentApp{Rules: map[string]string{"s.cedarschema": schema, "r.cedar": appPolicy}}
	if with := withConsole(app); len(with) != 2 {
		t.Errorf("an app that doesn't ask for it has %v", with)
	}
}
