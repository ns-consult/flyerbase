package environments

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// ExportAudience is what a caller's service account token must be for.
const ExportAudience = "flyerbase-export"

// Exporter serves the files that take an app to another cluster, and keeps the
// secrets of apps' functions (secrets.go):
//
//	GET /v1/environments/{name}/export    Authorization: Bearer <service account token>
//
// The caller needs the Kubernetes right to get environments/export, which is a
// right to everything that is in the app, its accounts and its signing key.
type Exporter struct {
	Mover
	Addr string
	// Kube reads the logs of apps' functions. Without it nobody gets them.
	Kube kubernetes.Interface
}

// NeedLeaderElection lets every replica serve.
func (*Exporter) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (e *Exporter) Start(ctx context.Context) error {
	srv := &http.Server{Addr: e.Addr, Handler: e.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(end)
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (e *Exporter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/environments/{name}/export", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		with := r.URL.Query()["with"]
		for _, env := range append([]string{name}, with...) {
			if ok, err := e.allowed(r.Context(), token, "get", "export", env); err != nil {
				slog.ErrorContext(r.Context(), "export", "environment", env, "err", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			} else if !ok {
				http.Error(w, "this takes the right to get environments/export", http.StatusForbidden)
				return
			}
		}
		out := &started{ResponseWriter: w}
		err := e.Export(r.Context(), name, out, with...)
		switch {
		case err == nil:
			slog.InfoContext(r.Context(), "exported", "environment", name)
		case out.yes:
			// Too late for a status. The connection breaks off, and the file has no end.
			slog.ErrorContext(r.Context(), "export", "environment", name, "err", err)
			panic(http.ErrAbortHandler)
		case apierrors.IsNotFound(err):
			http.Error(w, "no such environment", http.StatusNotFound)
		case errors.Is(err, ErrNoApp):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			slog.ErrorContext(r.Context(), "export", "environment", name, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	})
	e.secrets(mux)
	if e.Kube != nil {
		e.logs(mux)
	}
	return mux
}

type started struct {
	http.ResponseWriter
	yes bool
}

var _ io.Writer = (*started)(nil)

func (s *started) Write(b []byte) (int, error) {
	if !s.yes {
		s.yes = true
		s.Header().Set("Content-Type", "application/x-tar")
		s.Header().Set("Cache-Control", "no-store")
	}
	return s.ResponseWriter.Write(b)
}

// allowed asks the API server who the caller is and what they may do.
func (e *Exporter) allowed(ctx context.Context, token, verb, subresource, env string) (bool, error) {
	if token == "" {
		return false, nil
	}
	who := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{ExportAudience}}}
	if err := e.Create(ctx, who); err != nil {
		return false, fmt.Errorf("token review: %w", err)
	}
	if !who.Status.Authenticated {
		return false, nil
	}
	may := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: who.Status.User.Username, UID: who.Status.User.UID, Groups: who.Status.User.Groups,
		ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: verb, Group: "flyerbase.dev", Resource: "environments", Subresource: subresource, Name: env}}}
	if err := e.Create(ctx, may); err != nil {
		return false, fmt.Errorf("access review: %w", err)
	}
	return may.Status.Allowed && !may.Status.Denied, nil
}

// errNotYet means that the controller is still making the environment.
var errNotYet = errors.New("the environment isn't ready yet")

// withApp is an environment that has an app and a namespace.
func (m *Mover) withApp(ctx context.Context, name string) (*v1alpha1.Environment, error) {
	env := &v1alpha1.Environment{}
	switch err := m.Get(ctx, client.ObjectKey{Name: name}, env); {
	case err != nil:
		return nil, err
	case env.Spec.App == nil:
		return nil, ErrNoApp
	case env.Status.Namespace == "":
		return nil, errNotYet
	}
	return env, nil
}

// forApp has do answer a caller who may verb a subresource of the environment {name}.
func (e *Exporter) forApp(verb, subresource string, do func(w http.ResponseWriter, r *http.Request, env *v1alpha1.Environment) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, name := r.Context(), r.PathValue("name")
		w.Header().Set("Cache-Control", "no-store")
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		ok, err := e.allowed(ctx, token, verb, subresource, name)
		if err == nil && !ok {
			http.Error(w, "this takes the right to "+verb+" environments/"+subresource, http.StatusForbidden)
			return
		}
		var env *v1alpha1.Environment
		if err == nil {
			env, err = e.withApp(ctx, name)
		}
		switch {
		case apierrors.IsNotFound(err):
			http.Error(w, "no such environment", http.StatusNotFound)
			return
		case errors.Is(err, ErrNoApp) || errors.Is(err, errNotYet):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case err == nil:
			err = do(w, r, env)
		}
		if err != nil {
			slog.ErrorContext(ctx, subresource, "environment", name, "verb", verb, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}
}
