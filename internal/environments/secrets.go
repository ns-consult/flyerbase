package environments

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		mux.HandleFunc(method+" /v1/environments/{name}/secrets"+path, func(w http.ResponseWriter, r *http.Request) {
			ctx, name := r.Context(), r.PathValue("name")
			w.Header().Set("Cache-Control", "no-store")
			broken := func(err error) {
				slog.ErrorContext(ctx, "secrets", "environment", name, "verb", verb, "err", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
			token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if ok, err := e.allowed(ctx, token, verb, "secrets", name); err != nil {
				broken(err)
				return
			} else if !ok {
				http.Error(w, "this takes the right to "+verb+" environments/secrets", http.StatusForbidden)
				return
			}
			var env v1alpha1.Environment
			err := e.Get(ctx, client.ObjectKey{Name: name}, &env)
			switch {
			case apierrors.IsNotFound(err):
				http.Error(w, "no such environment", http.StatusNotFound)
				return
			case err != nil:
				broken(err)
				return
			case env.Spec.App == nil:
				http.Error(w, ErrNoApp.Error(), http.StatusConflict)
				return
			case env.Status.Namespace == "":
				http.Error(w, "the environment isn't ready yet", http.StatusConflict)
				return
			}
			if err := do(w, r, &fnsecrets.Store{Client: e.Client, Namespace: env.Status.Namespace, Codebase: AppCodebase}); err != nil {
				broken(err)
			}
		})
	}
	handle(http.MethodGet, "", "get", func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error {
		secret, err := s.Read(r.Context())
		if err != nil {
			return err
		}
		times, out := fnsecrets.Times(secret), []AppSecret{}
		for _, name := range slices.Sorted(maps.Keys(secret.Data)) {
			out = append(out, AppSecret{Name: name, Set: times[name]})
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
		done, err := s.Set(r.Context(), name, value, appSecrets)
		if errors.Is(err, fnsecrets.ErrTooMuch) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return nil
		}
		if err != nil {
			return err
		}
		if err := restartFunctions(r.Context(), s.Client, s.Namespace); err != nil {
			return err
		}
		slog.InfoContext(r.Context(), "secret set", "environment", r.PathValue("name"), "secret", name, "changed", done.Saved, "restarted", len(done.Restarted))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	handle(http.MethodDelete, "/{secret}", "delete", func(w http.ResponseWriter, r *http.Request, s *fnsecrets.Store) error {
		if err := s.Delete(r.Context(), r.PathValue("secret")); err != nil {
			return err
		}
		if err := restartFunctions(r.Context(), s.Client, s.Namespace); err != nil {
			return err
		}
		slog.InfoContext(r.Context(), "secret deleted", "environment", r.PathValue("name"), "secret", r.PathValue("secret"))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
