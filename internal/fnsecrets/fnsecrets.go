// Package fnsecrets keeps the secrets of a codebase's functions in a Kubernetes Secret.
package fnsecrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
)

const (
	// CodebaseLabel names the codebase that a Function or a Secret is of.
	CodebaseLabel = "flyerbase.dev/codebase"
	// ChangedAnnotation has, as JSON, when each key of a codebase's Secret was set.
	ChangedAnnotation = "flyerbase.dev/secrets-changed"
)

var nameLike = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CheckName says what is wrong with the name of a new secret.
func CheckName(name string) error {
	if !nameLike.MatchString(name) {
		return fmt.Errorf("%q can't be the name of a secret: functions read it from a variable of this name, so it takes letters, digits and _, and doesn't begin with a digit", name)
	}
	if functions.Reserved(name) {
		return fmt.Errorf("%s is set by the platform in every function: take another name", name)
	}
	return nil
}

// SecretOf is the name of the Secret that has a codebase's secrets.
// migrate/firebase-bridge/src/codebase.ts has the same.
func SecretOf(codebase string) string { return codebase + "-secrets" }

// Ref is the secret that a variable comes from, if it comes from one.
func Ref(e corev1.EnvVar) *corev1.SecretKeySelector {
	if e.ValueFrom == nil {
		return nil
	}
	return e.ValueFrom.SecretKeyRef
}

// Store is the secrets of one codebase in one namespace.
type Store struct {
	Client              client.Client
	Namespace, Codebase string
	Now                 func() time.Time // nil is time.Now
}

// Read gives the codebase's Secret, an empty one without a resource version if there is none.
func (s *Store) Read(ctx context.Context) (*corev1.Secret, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: SecretOf(s.Codebase)}}
	return secret, client.IgnoreNotFound(s.Client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
}

// Times says when the keys of a Secret were set, as far as that is known.
func Times(secret *corev1.Secret) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(secret.Annotations[ChangedAnnotation]), &out) // a hint, so a broken one is none
	return out
}

// Change saves what f does to the Secret's data, unless it does nothing. A change that
// somebody else makes meanwhile stays.
func (s *Store) Change(ctx context.Context, f func(data map[string][]byte, times map[string]string) error) (*corev1.Secret, error) {
	var secret *corev1.Secret
	again := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	err := retry.OnError(retry.DefaultRetry, again, func() error {
		var err error
		if secret, err = s.Read(ctx); err != nil {
			return err
		}
		if len(secret.OwnerReferences) > 0 {
			return fmt.Errorf("%s %s owns the Secret %s: change it there", secret.OwnerReferences[0].Kind, secret.OwnerReferences[0].Name, secret.Name)
		}
		if secret.Labels["app.kubernetes.io/managed-by"] == "Helm" {
			return fmt.Errorf("a Helm chart made the Secret %s, and its next upgrade would take a change back: change it there", secret.Name)
		}
		data, times := maps.Clone(secret.Data), Times(secret)
		if data == nil {
			data = map[string][]byte{}
		}
		if err := f(data, times); err != nil {
			return err
		}
		if maps.EqualFunc(data, secret.Data, bytes.Equal) {
			return nil
		}
		raw, err := json.Marshal(times)
		if err != nil {
			return err
		}
		secret.Data = data
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, ChangedAnnotation, string(raw))
		if secret.ResourceVersion != "" {
			return s.Client.Update(ctx, secret)
		}
		secret.Labels = map[string]string{"app.kubernetes.io/managed-by": "flyerbase", CodebaseLabel: s.Codebase}
		return s.Client.Create(ctx, secret)
	})
	return secret, err
}

// Users names what reads each of the secrets, whichever codebase it is of itself.
func (s *Store) Users(ctx context.Context) (map[string][]string, error) {
	out, _, err := s.users(ctx)
	return out, err
}

func (s *Store) users(ctx context.Context) (map[string][]string, map[string][]*v1alpha1.Function, error) {
	all, byFunction := map[string][]string{}, map[string][]*v1alpha1.Function{}
	var fns v1alpha1.FunctionList
	if err := s.Client.List(ctx, &fns, client.InNamespace(s.Namespace)); err != nil && !unknownKind(err) {
		return nil, nil, err
	}
	for i := range fns.Items {
		fn := &fns.Items[i]
		for key := range s.keys(fn.Spec.Env) {
			byFunction[key] = append(byFunction[key], fn)
			all[key] = append(all[key], fn.Name)
		}
	}
	var jobs v1alpha1.BatchJobList
	if err := s.Client.List(ctx, &jobs, client.InNamespace(s.Namespace)); err != nil && !unknownKind(err) {
		return nil, nil, err
	}
	for i := range jobs.Items {
		for key := range s.keys(jobs.Items[i].Spec.Env) {
			all[key] = append(all[key], "job "+jobs.Items[i].Name)
		}
	}
	return all, byFunction, nil
}

func unknownKind(err error) bool { return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) }

// keys are those of the codebase's Secret that an env reads.
func (s *Store) keys(env []corev1.EnvVar) map[string]bool {
	out := map[string]bool{}
	for _, e := range env {
		if ref := Ref(e); ref != nil && ref.Name == SecretOf(s.Codebase) {
			out[ref.Key] = true
		}
	}
	return out
}

// Limits are how much a Store may hold. Zero is no limit.
type Limits struct{ Names, Value, Total int }

// ErrTooMuch is over a limit.
var ErrTooMuch = errors.New("too much")

// Done is what Set did.
type Done struct {
	Saved     bool     // false: it had this value
	Users     []string // what reads it
	Restarted []string // the functions that start again with the value
}

// Set saves a value and has the functions that read it start again. With an error and a
// Done, the value is saved, and Set with the same value does the rest.
func (s *Store) Set(ctx context.Context, name string, value []byte, limits ...Limits) (*Done, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	done := &Done{}
	secret, err := s.Change(ctx, func(data map[string][]byte, times map[string]string) error {
		old, there := data[name]
		if done.Saved = !there || !bytes.Equal(old, value); done.Saved {
			data[name], times[name] = value, now().UTC().Format(time.RFC3339Nano)
		}
		for _, l := range limits {
			total := 0
			for _, v := range data {
				total += len(v)
			}
			if over(len(data), l.Names) || over(len(value), l.Value) || over(total, l.Total) {
				return fmt.Errorf("%w: at most %d secrets, %d bytes each and %d together", ErrTooMuch, l.Names, l.Value, l.Total)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	all, byFunction, err := s.users(ctx)
	if err != nil {
		return done, err
	}
	done.Users = all[name]
	// An earlier run may have saved the value and not got here.
	at := Times(secret)[name]
	for _, fn := range byFunction[name] {
		if !older(fn.Annotations[functions.SecretsAnnotation], at) {
			continue
		}
		before := client.MergeFrom(fn.DeepCopy())
		metav1.SetMetaDataAnnotation(&fn.ObjectMeta, functions.SecretsAnnotation, at)
		if err := s.Client.Patch(ctx, fn, before); err != nil {
			return done, fmt.Errorf("%s: %w", fn.Name, err)
		}
		done.Restarted = append(done.Restarted, fn.Name)
	}
	return done, nil
}

func over(n, limit int) bool { return limit > 0 && n > limit }

// older says whether a time, if any, is before another.
func older(a, b string) bool {
	to, err := time.Parse(time.RFC3339Nano, b)
	if err != nil {
		return false // nobody knows when it was set
	}
	from, err := time.Parse(time.RFC3339Nano, a)
	return err != nil || from.Before(to)
}

// Delete deletes secrets.
func (s *Store) Delete(ctx context.Context, names ...string) error {
	_, err := s.Change(ctx, func(data map[string][]byte, times map[string]string) error {
		for _, k := range names {
			delete(data, k)
			delete(times, k)
		}
		return nil
	})
	return err
}
