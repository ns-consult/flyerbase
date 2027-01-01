package environments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/statebackup"
)

// Mover takes an app from one cluster to another in a file.
type Mover struct {
	client.Client
	// NATSURL is where the cluster's NATS can be reached.
	NATSURL string
	// Say hears what Import is doing.
	Say func(format string, args ...any)
}

// ErrNoApp means that the controller doesn't run what is in the environment, so
// it doesn't know what would have to be in the file.
var ErrNoApp = errors.New("only an environment with a spec.app can be taken along")

func (m *Mover) connect(ctx context.Context, ns string) (jetstream.JetStream, func(), error) {
	var s corev1.Secret
	if err := m.Get(ctx, client.ObjectKey{Namespace: ns, Name: SeedSecret}, &s); err != nil {
		return nil, nil, err
	}
	auth, err := natsconn.Seed(string(s.Data[SeedKey]))
	if err != nil {
		return nil, nil, err
	}
	nc, err := natsconn.Connect(m.NATSURL, auth, nats.Name("flyerbase move"))
	if err != nil {
		return nil, nil, fmt.Errorf("NATS: %w", err)
	}
	js, err := jetstream.New(nc)
	return js, nc.Close, err
}

// Export writes the environment to w, as it runs, and with it others of its project.
func (m *Mover) Export(ctx context.Context, env string, w io.Writer, with ...string) error {
	var parts []statebackup.Part
	for _, name := range append([]string{env}, with...) {
		p, done, err := m.part(ctx, name)
		if err != nil {
			return err
		}
		defer done()
		parts = append(parts, p)
	}
	return statebackup.WriteFile(ctx, w, parts[0], parts[1:]...)
}

func (m *Mover) part(ctx context.Context, env string) (out statebackup.Part, done func(), err error) {
	if out, err = m.Look(ctx, env); err != nil {
		return out, nil, err
	}
	out.JS, done, err = m.connect(ctx, "fb-"+env)
	return out, done, err
}

// Look reads what an environment has beside its streams.
func (m *Mover) Look(ctx context.Context, env string) (out statebackup.Part, err error) {
	var e v1alpha1.Environment
	if err := m.Get(ctx, client.ObjectKey{Name: env}, &e); err != nil {
		return out, err
	}
	if e.Spec.App == nil {
		return out, ErrNoApp
	}
	if e.Status.Namespace == "" {
		return out, fmt.Errorf("environment %s isn't ready", env)
	}
	var p v1alpha1.Project
	if err := m.Get(ctx, client.ObjectKey{Name: e.Spec.Project}, &p); err != nil {
		return out, err
	}
	var key corev1.Secret
	if err := m.Get(ctx, client.ObjectKey{Namespace: e.Status.Namespace, Name: SigningKeySecret}, &key); err != nil {
		return out, err
	}
	store := fnsecrets.Store{Client: m.Client, Namespace: e.Status.Namespace, Codebase: AppCodebase}
	secrets, err := store.Read(ctx)
	if err != nil && !apierrors.IsForbidden(err) { // without deploy/environments/secrets there are none
		return out, err
	}
	return statebackup.Part{App: statebackup.App{Project: e.Spec.Project, Env: e.Spec.Environment, Name: p.Spec.DisplayName,
		Rules: e.Spec.App.Rules, Types: e.Spec.App.Types, Indexes: e.Spec.App.Indexes, Functions: e.Spec.App.Functions,
		Secrets: slices.Sorted(maps.Keys(secrets.Data)), SigningKey: key.Data["key.pem"]}}, nil
}

// errRuns means that an environment with an app is there already.
var errRuns = errors.New("runs here already: delete it first, or import on another cluster")

// Import makes the environments that f holds, with their data, and starts them. Run again
// after a failure, it goes on.
func (m *Mover) Import(ctx context.Context, f *statebackup.File) (*v1alpha1.Environment, error) {
	for _, w := range f.With {
		e, err := m.start(ctx, w)
		if errors.Is(err, errRuns) {
			// Ours from the run before, if it signs with the same key.
			var key corev1.Secret
			if err := m.Get(ctx, client.ObjectKey{Namespace: e.Status.Namespace, Name: SigningKeySecret}, &key); err != nil {
				return nil, err
			}
			if bytes.Equal(key.Data["key.pem"], w.App.SigningKey) {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return m.start(ctx, f)
}

func (m *Mover) start(ctx context.Context, f *statebackup.File) (*v1alpha1.Environment, error) {
	app := f.App
	if err := checkRules(app.Rules); err != nil {
		return nil, err
	}
	name := app.Project + "-" + app.Env
	err := m.Create(ctx, &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: app.Project}, Spec: v1alpha1.ProjectSpec{DisplayName: app.Name}})
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil, errors.New("this cluster has no Project resource: install deploy/environments first (docs/projects.md)")
	}
	if client.IgnoreAlreadyExists(err) != nil {
		return nil, err
	}
	// Without its app at first: services that start would make streams of their own.
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.EnvironmentSpec{Project: app.Project, Environment: app.Env}}
	if err := m.Create(ctx, env); client.IgnoreAlreadyExists(err) != nil {
		return nil, err
	}
	m.Say("waiting for the namespace, the database and the event log of %s", name)
	if err := m.until(ctx, env, "Ready"); err != nil {
		return nil, err
	}
	if env.Spec.App != nil {
		return env, fmt.Errorf("%s %w", name, errRuns)
	}
	ns := env.Status.Namespace
	js, done, err := m.connect(ctx, ns)
	if err != nil {
		return nil, err
	}
	defer done()
	m.Say("writing the data back")
	if err := f.Restore(ctx, js, statebackup.RestoreOptions{Replicas: int(env.Status.NATSReplicas)}); err != nil {
		return nil, err
	}
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: SigningKeySecret}, Data: map[string][]byte{"key.pem": app.SigningKey}}
	if err := m.Create(ctx, key); apierrors.IsAlreadyExists(err) {
		if err := m.Get(ctx, client.ObjectKeyFromObject(key), key); err != nil {
			return nil, err
		}
		if !bytes.Equal(key.Data["key.pem"], app.SigningKey) {
			return nil, fmt.Errorf("namespace %s has a signing key of its own", ns)
		}
	} else if err != nil {
		return nil, err
	}
	m.Say("starting the app")
	before := client.MergeFrom(env.DeepCopy())
	env.Spec.App = &v1alpha1.EnvironmentApp{Rules: maps.Clone(app.Rules), Types: maps.Clone(app.Types), Indexes: app.Indexes, Functions: app.Functions.DeepCopy()}
	if err := m.Patch(ctx, env, before); err != nil {
		return nil, err
	}
	if len(app.Secrets) > 0 {
		m.Say("the file has no secrets, so its functions lack them until you set them again: %s", strings.Join(app.Secrets, ", "))
	}
	return env, m.until(ctx, env, v1alpha1.ConditionInstalled)
}

// until waits for a condition of what the environment says now.
func (m *Mover) until(ctx context.Context, env *v1alpha1.Environment, condition string) error {
	last := "the controller hasn't answered; is it running, with -app-values?"
	for {
		if err := m.Get(ctx, client.ObjectKeyFromObject(env), env); err != nil && ctx.Err() == nil {
			return err
		}
		if c := meta.FindStatusCondition(env.Status.Conditions, condition); c != nil && c.ObservedGeneration == env.Generation {
			if c.Status == metav1.ConditionTrue {
				return nil
			}
			last = c.Reason + ": " + c.Message
			if c.Reason == "NoCapacity" || c.Reason == "NamespaceExists" {
				return fmt.Errorf("environment %s: %s", env.Name, last)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("environment %s: %s", env.Name, last)
		case <-time.After(time.Second):
		}
	}
}
