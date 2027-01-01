package environments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
)

// Site is the one site of an app that the controller runs.
const Site = "www"

// Refused is the controller's reason why what an app was to run doesn't count.
type Refused struct{ Reason string }

func (r Refused) Error() string { return r.Reason }

// Beside makes an environment that runs what another one of its project does, and no data,
// unless it is there, and waits until it runs.
func (m *Mover) Beside(ctx context.Context, project, env, like string) error {
	e := &v1alpha1.Environment{}
	err := m.Get(ctx, client.ObjectKey{Name: project + "-" + env}, e)
	if apierrors.IsNotFound(err) {
		var from v1alpha1.Environment
		if err := m.Get(ctx, client.ObjectKey{Name: project + "-" + like}, &from); err != nil {
			return err
		}
		e = &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: project + "-" + env},
			Spec: v1alpha1.EnvironmentSpec{Project: project, Environment: env, App: from.Spec.App.DeepCopy()}}
		err = m.Create(ctx, e)
	}
	if err != nil {
		return err
	}
	return m.until(ctx, e, v1alpha1.ConditionInstalled)
}

// Run has an environment run app, once the controller has taken it.
func (m *Mover) Run(ctx context.Context, env string, app v1alpha1.EnvironmentApp) error {
	e := &v1alpha1.Environment{}
	if err := m.Get(ctx, client.ObjectKey{Name: env}, e); err != nil {
		return err
	}
	if e.Spec.App == nil {
		return ErrNoApp
	}
	app.Indexes, app.Console = e.Spec.App.Indexes, e.Spec.App.Console
	before := client.MergeFromWithOptions(e.DeepCopy(), client.MergeFromWithOptimisticLock{})
	e.Spec.App = &app
	if err := m.Patch(ctx, e, before); apierrors.IsInvalid(err) {
		return Refused{err.Error()}
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		c := meta.FindStatusCondition(e.Status.Conditions, v1alpha1.ConditionInstalled)
		if c != nil && c.ObservedGeneration >= e.Generation {
			if c.Status == metav1.ConditionTrue {
				return nil
			}
			if strings.HasPrefix(c.Reason, "Invalid") || c.Reason == "NoFunctions" {
				return Refused{c.Message}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: what it runs is saved, and wasn't in force after a minute", env)
		case <-time.After(500 * time.Millisecond):
		}
		if err := m.Get(ctx, client.ObjectKeyFromObject(e), e); err != nil && ctx.Err() == nil {
			return err
		}
	}
}

func (m *Mover) site(ctx context.Context, project, env string) (hosting.Env, func(), error) {
	var e v1alpha1.Environment
	if err := m.Get(ctx, client.ObjectKey{Name: project + "-" + env}, &e); err != nil {
		return hosting.Env{}, nil, err
	}
	js, done, err := m.connect(ctx, e.Status.Namespace)
	if err != nil {
		return hosting.Env{}, nil, err
	}
	out := hosting.Env{Project: project, Env: env, JS: js, Replicas: int(e.Status.NATSReplicas)}
	blobs, err := hosting.NewNATSBlobs(ctx, js, project, env, out.Replicas)
	if err == nil { // a new environment's own service may not have got there yet
		err = out.Create(ctx)
	}
	if err != nil {
		done()
		return hosting.Env{}, nil, err
	}
	out.Blobs = blobs
	return out, done, nil
}

// Published says whether an environment has a page.
func (m *Mover) Published(ctx context.Context, project, env string) (bool, error) {
	s, done, err := m.site(ctx, project, env)
	if err != nil {
		return false, err
	}
	defer done()
	_, err = s.Current(ctx, Site, hosting.Live)
	if errors.Is(err, hosting.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Console has an environment's app let a console at its data (spec.app.console).
func (m *Mover) Console(ctx context.Context, env string) error {
	e := &v1alpha1.Environment{}
	if err := m.Get(ctx, client.ObjectKey{Name: env}, e); err != nil {
		return err
	}
	if e.Spec.App == nil {
		return ErrNoApp
	}
	if e.Spec.App.Console {
		return nil
	}
	before := client.MergeFromWithOptions(e.DeepCopy(), client.MergeFromWithOptimisticLock{})
	e.Spec.App.Console = true
	if err := m.Patch(ctx, e, before); err != nil {
		return err
	}
	return m.until(ctx, e, v1alpha1.ConditionInstalled)
}

// Publish puts a page's files online in an environment. Those that like serves and the
// repository doesn't have, because whoever hosted the app added them (keep), stay.
func (m *Mover) Publish(ctx context.Context, project, env, like string, files map[string][]byte, keep func(name string) bool, by event.Origin) error {
	to, done, err := m.site(ctx, project, env)
	if err != nil {
		return err
	}
	defer done()
	from, doneFrom, err := m.site(ctx, project, like)
	if err != nil {
		return err
	}
	defer doneFrom()

	all := map[string][]byte{}
	release := &hosting.Manifest{Files: map[string]hosting.File{}}
	now, err := from.Current(ctx, Site, hosting.Live)
	if err != nil {
		return fmt.Errorf("the page of %s: %w", like, err)
	}
	was, err := from.Manifest(ctx, Site, now.Release)
	if err != nil {
		return err
	}
	release.Config = was.Config
	for at, f := range was.Files {
		if name := strings.TrimPrefix(at, "/"); keep(name) {
			if all[name], err = from.Blobs.Get(ctx, from.BlobKey(Site, f.Hash)); err != nil {
				return err
			}
		}
	}
	maps.Copy(all, files)
	tmp, err := os.MkdirTemp("", "flyerbase-page-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	local, err := lay(tmp, release, all)
	if err != nil {
		return err
	}
	id, _, err := to.Upload(ctx, Site, release, local)
	if err != nil {
		return err
	}
	_, err = to.Release(ctx, Site, hosting.Live, id, by)
	return err
}

// lay puts files at dir for an upload, and into the release. It says where each one is.
func lay(dir string, release *hosting.Manifest, files map[string][]byte) (map[string]string, error) {
	local := map[string]string{}
	for name, b := range files {
		sum := sha256.Sum256(b)
		hash := hex.EncodeToString(sum[:])
		kind := mime.TypeByExtension(path.Ext(name))
		if kind == "" {
			kind = "application/octet-stream"
		}
		at := filepath.Join(dir, hash)
		release.Files["/"+name], local["/"+name] = hosting.File{Hash: hash, Size: int64(len(b)), ContentType: kind}, at
		if err := os.WriteFile(at, b, 0o600); err != nil {
			return nil, err
		}
	}
	return local, nil
}
