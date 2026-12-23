package console

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// RunView is a SwarmRun as the console shows it.
type RunView struct {
	Name    string                  `json:"name"`
	Created metav1.Time             `json:"created"`
	Spec    v1alpha1.SwarmRunSpec   `json:"spec"`
	Status  v1alpha1.SwarmRunStatus `json:"status"`
}

// ConsoleHeader must be on every request that changes something. A browser
// sends a custom header across origins only after a CORS preflight, which
// the console never grants, so another site can't launch or stop runs
// through a port-forwarded console.
const ConsoleHeader = "X-Flyerbase-Console"

func (s *Server) runs(r *http.Request, swarm string) ([]RunView, error) {
	if s.Kube == nil {
		return nil, nil
	}
	list, err := s.Kube.Resource(swarmRunsGVR).Namespace(s.Namespace).List(r.Context(), metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return nil, nil // no SwarmRun CRD, or runs are off for this console
		}
		return nil, fmt.Errorf("list swarm runs: %w", err)
	}
	var out []RunView
	for _, u := range list.Items {
		var run v1alpha1.SwarmRun
		if runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &run) != nil {
			continue
		}
		if swarm != "" && run.Spec.Swarm != swarm {
			continue
		}
		out = append(out, RunView{Name: run.Name, Created: run.CreationTimestamp, Spec: run.Spec, Status: run.Status})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created.Time) })
	return out, nil
}

// LaunchRequest is the console's form for a new run.
type LaunchRequest struct {
	Goal     string `json:"goal"`
	DoneWhen string `json:"doneWhen,omitempty"`
	Role     string `json:"role,omitempty"`
	Tokens   int    `json:"tokens,omitempty"`
}

// writable refuses a write the console may not make, and reports whether it
// answered.
func (s *Server) writable(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case s.public(r):
		http.Error(w, "only the console's owner can change things here: sign in at /auth/login", http.StatusForbidden)
	case !s.Launch || s.Kube == nil:
		http.Error(w, "launching is off in this console (console.runs.enabled)", http.StatusForbidden)
	case r.Header.Get(ConsoleHeader) != "1":
		http.Error(w, "missing "+ConsoleHeader+" header", http.StatusForbidden)
	case !sameOrigin(r):
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
	default:
		return false
	}
	return true
}

func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func (s *Server) launch(w http.ResponseWriter, r *http.Request) {
	if s.writable(w, r) {
		return
	}
	sw := s.findSwarm(r.PathValue("name"))
	if sw == nil {
		http.Error(w, "no such swarm", http.StatusNotFound)
		return
	}
	var req LaunchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Goal = strings.TrimSpace(req.Goal)
	switch {
	case req.Goal == "" || len(req.Goal) > 4000:
		http.Error(w, "goal must be 1 to 4000 characters", http.StatusBadRequest)
		return
	case req.Role != "" && !sw.HasRole(req.Role):
		http.Error(w, fmt.Sprintf("swarm %s has no role %q", sw.Metadata.Name, req.Role), http.StatusBadRequest)
		return
	case req.Tokens < 0:
		http.Error(w, "tokens must not be negative", http.StatusBadRequest)
		return
	}
	run := &v1alpha1.SwarmRun{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "SwarmRun"},
		ObjectMeta: metav1.ObjectMeta{Name: runName(sw.Metadata.Name), Namespace: s.Namespace},
		Spec: v1alpha1.SwarmRunSpec{Swarm: sw.Metadata.Name, Goal: v1alpha1.Goal{Text: req.Goal, DoneWhen: strings.TrimSpace(req.DoneWhen)},
			Role: req.Role, Budget: v1alpha1.RunBudget{Tokens: req.Tokens}},
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(run)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	created, err := s.Kube.Resource(swarmRunsGVR).Namespace(s.Namespace).Create(r.Context(), &unstructured.Unstructured{Object: raw}, metav1.CreateOptions{})
	if err != nil {
		kubeError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]string{"name": created.GetName()})
}

func (s *Server) stopRun(w http.ResponseWriter, r *http.Request) {
	if s.writable(w, r) {
		return
	}
	patch := []byte(`{"spec":{"stop":true}}`)
	_, err := s.Kube.Resource(swarmRunsGVR).Namespace(s.Namespace).Patch(r.Context(), r.PathValue("run"), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		kubeError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"stopping": true})
}

// runName is the swarm's name and a random suffix, as generateName would
// make, but known before the create.
func runName(swarm string) string {
	const letters = "bcdfghjklmnpqrstvwxz2456789"
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	if len(swarm) > 56 {
		swarm = swarm[:56]
	}
	return swarm + "-" + string(b)
}

func kubeError(w http.ResponseWriter, err error) {
	var st apierrors.APIStatus
	if errors.As(err, &st) && st.Status().Code != 0 {
		http.Error(w, st.Status().Message, int(st.Status().Code))
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}
