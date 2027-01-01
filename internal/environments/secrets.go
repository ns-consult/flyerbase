package environments

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
)

// AppCodebase is the codebase of the functions in spec.app.
const AppCodebase = "app"

// appSecrets is how much one app may keep.
var appSecrets = fnsecrets.Limits{Names: 50, Value: 64 << 10, Total: 512 << 10}

// AppSecret is a secret of an app, as far as anybody is told.
type AppSecret struct {
	Name string `json:"name"`
	// Set is when, and empty if nobody knows.
	Set string `json:"set,omitempty"`
}

// secretsIn are the secrets of the app whose namespace that is.
func (m *Mover) secretsIn(namespace string) *fnsecrets.Store {
	return &fnsecrets.Store{Client: m.Client, Namespace: namespace, Codebase: AppCodebase}
}

func (m *Mover) secretsOf(ctx context.Context, env string) (*fnsecrets.Store, error) {
	e, err := m.withApp(ctx, env)
	if err != nil {
		return nil, err
	}
	return m.secretsIn(e.Status.Namespace), nil
}

// Secrets lists those of an environment's app, without their values.
func (m *Mover) Secrets(ctx context.Context, env string) ([]AppSecret, error) {
	s, err := m.secretsOf(ctx, env)
	if err != nil {
		return nil, err
	}
	return namesOf(ctx, s)
}

func namesOf(ctx context.Context, s *fnsecrets.Store) ([]AppSecret, error) {
	secret, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	times, out := fnsecrets.Times(secret), []AppSecret{}
	for _, name := range slices.Sorted(maps.Keys(secret.Data)) {
		out = append(out, AppSecret{Name: name, Set: times[name]})
	}
	return out, nil
}

// SetSecret gives a secret of an environment's app its value, and starts the functions
// again. An error is Refused if the name or the value can't be one.
func (m *Mover) SetSecret(ctx context.Context, env, name string, value []byte) error {
	if err := fnsecrets.CheckName(name); err != nil {
		return Refused{err.Error()}
	}
	if len(value) == 0 {
		return Refused{"a secret needs a value"}
	}
	s, err := m.secretsOf(ctx, env)
	if err != nil {
		return err
	}
	_, err = setSecret(ctx, s, name, value)
	if errors.Is(err, fnsecrets.ErrTooMuch) {
		return Refused{err.Error()}
	}
	return err
}

func setSecret(ctx context.Context, s *fnsecrets.Store, name string, value []byte) (*fnsecrets.Done, error) {
	done, err := s.Set(ctx, name, value, appSecrets)
	if err != nil {
		return nil, err
	}
	return done, restartFunctions(ctx, s.Client, s.Namespace)
}

// DeleteSecret deletes one of an environment's app, and starts the functions again.
func (m *Mover) DeleteSecret(ctx context.Context, env, name string) error {
	s, err := m.secretsOf(ctx, env)
	if err != nil {
		return err
	}
	return deleteSecret(ctx, s, name)
}

func deleteSecret(ctx context.Context, s *fnsecrets.Store, name string) error {
	if err := s.Delete(ctx, name); err != nil {
		return err
	}
	return restartFunctions(ctx, s.Client, s.Namespace)
}

// secrets serves the secrets of an app's functions:
//
//	GET    /v1/environments/{name}/secrets            {"secrets": [{"name", "set"}]}
//	PUT    /v1/environments/{name}/secrets/{secret}   the body is the value
//	DELETE /v1/environments/{name}/secrets/{secret}
//
// The caller needs the Kubernetes right to get, update or delete environments/secrets.
// No answer, error or log line has a value: whoever may set them can't read them.
func (e *Exporter) secrets(mux *http.ServeMux) {
	handle := func(method, path, verb string, do func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error) {
		mux.HandleFunc(method+" /v1/environments/{name}/secrets"+path, e.forApp(verb, "secrets", func(w http.ResponseWriter, r *http.Request, env *v1alpha1.Environment) error {
			return do(w, r, e.secretsIn(env.Status.Namespace))
		}))
	}
	handle(http.MethodGet, "", "get", func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error {
		out, err := namesOf(r.Context(), s)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]any{"secrets": out})
	})
	handle(http.MethodPut, "/{secret}", "update", func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error {
		name := r.PathValue("secret")
		if err := fnsecrets.CheckName(name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil
		}
		value, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(appSecrets.Value)))
		var large *http.MaxBytesError
		switch {
		case errors.As(err, &large):
			http.Error(w, "the value is too large", http.StatusRequestEntityTooLarge)
			return nil
		case err != nil || len(value) == 0:
			http.Error(w, "want the value as the body", http.StatusBadRequest)
			return nil
		}
		done, err := setSecret(r.Context(), s, name, value)
		if errors.Is(err, fnsecrets.ErrTooMuch) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return nil
		}
		if err != nil {
			return err
		}
		slog.InfoContext(r.Context(), "secret set", "environment", r.PathValue("name"), "secret", name, "changed", done.Saved, "restarted", len(done.Restarted))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	handle(http.MethodDelete, "/{secret}", "delete", func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error {
		if err := deleteSecret(r.Context(), s, r.PathValue("secret")); err != nil {
			return err
		}
		slog.InfoContext(r.Context(), "secret deleted", "environment", r.PathValue("name"), "secret", r.PathValue("secret"))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
