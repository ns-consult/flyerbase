package rollout

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// SpecJSON is the wire form of a Spec: durations as Go duration strings
// ("90s", "5m") instead of nanoseconds.
type SpecJSON struct {
	ID        string `json:"id"`
	Kind      Kind   `json:"kind"`
	Target    string `json:"target"`
	Stable    string `json:"stable"`
	Candidate string `json:"candidate"`
	Strategy  struct {
		Steps []struct {
			Weight  int      `json:"weight"`
			Mirror  bool     `json:"mirror,omitempty"`
			Hold    string   `json:"hold,omitempty"`
			Pause   bool     `json:"pause,omitempty"`
			Cohorts []Cohort `json:"cohorts,omitempty"`
		} `json:"steps"`
		Checks   []Check `json:"checks,omitempty"`
		Interval string  `json:"interval,omitempty"`
	} `json:"strategy"`
	Members []Member `json:"members,omitempty"`
}

// Spec converts the wire form.
func (j SpecJSON) Spec() (Spec, error) {
	s := Spec{ID: j.ID, Kind: j.Kind, Target: j.Target, Stable: j.Stable, Candidate: j.Candidate, Members: j.Members}
	dur := func(v string) (time.Duration, error) {
		if v == "" {
			return 0, nil
		}
		return time.ParseDuration(v)
	}
	var err error
	if s.Strategy.Interval, err = dur(j.Strategy.Interval); err != nil {
		return s, fmt.Errorf("%w: interval: %w", ErrInvalid, err)
	}
	for i, st := range j.Strategy.Steps {
		h, err := dur(st.Hold)
		if err != nil {
			return s, fmt.Errorf("%w: step %d hold: %w", ErrInvalid, i, err)
		}
		s.Strategy.Steps = append(s.Strategy.Steps, Step{Weight: st.Weight, Mirror: st.Mirror, Hold: h, Pause: st.Pause, Cohorts: st.Cohorts})
	}
	s.Strategy.Checks = j.Strategy.Checks
	return s, nil
}

// view is a rollout as the API shows it.
type view struct {
	ID        string   `json:"id"`
	Kind      Kind     `json:"kind"`
	Target    string   `json:"target"`
	Stable    string   `json:"stable"`
	Candidate string   `json:"candidate"`
	Steps     int      `json:"steps"`
	Status    Status   `json:"status"`
	Checks    []string `json:"checks,omitempty"`
	Members   []Member `json:"members,omitempty"`
}

func toView(r Rollout) view {
	v := view{ID: r.Spec.ID, Kind: r.Spec.Kind, Target: r.Spec.Target, Stable: r.Spec.Stable,
		Candidate: r.Spec.Candidate, Steps: len(r.Spec.Strategy.Steps), Status: r.Status, Members: r.Spec.Members}
	for _, c := range r.Spec.Strategy.Checks {
		v.Checks = append(v.Checks, c.Name)
	}
	return v
}

// Handler serves the rollouts API.
//
//	POST /v1/rollouts              start (body: SpecJSON)
//	GET  /v1/rollouts              list
//	GET  /v1/rollouts/{id}         one rollout
//	POST /v1/rollouts/{id}/resume  continue a paused step
//	POST /v1/rollouts/{id}/abort   roll back now (body: {"reason": "..."}, optional)
//
// The caller is trusted: put the API behind the gateway's operator check.
func Handler(m *Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/rollouts", func(w http.ResponseWriter, r *http.Request) {
		var j SpecJSON
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&j); err != nil {
			httpError(w, fmt.Errorf("%w: %w", ErrInvalid, err))
			return
		}
		spec, err := j.Spec()
		if err != nil {
			httpError(w, err)
			return
		}
		ro, err := m.Start(r.Context(), spec)
		if err != nil {
			httpError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, toView(ro))
	})
	mux.HandleFunc("GET /v1/rollouts", func(w http.ResponseWriter, _ *http.Request) {
		out := []view{}
		for _, r := range m.List() {
			out = append(out, toView(r))
		}
		writeJSON(w, http.StatusOK, map[string]any{"rollouts": out})
	})
	mux.HandleFunc("GET /v1/rollouts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ro, err := m.Get(r.PathValue("id"))
		if err != nil {
			httpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toView(ro))
	})
	mux.HandleFunc("POST /v1/rollouts/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		ro, err := m.Resume(r.Context(), r.PathValue("id"))
		if err != nil {
			httpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toView(ro))
	})
	mux.HandleFunc("POST /v1/rollouts/{id}/abort", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
		ro, err := m.Abort(r.Context(), r.PathValue("id"), body.Reason)
		if err != nil {
			httpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toView(ro))
	})
	return mux
}

func httpError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, ErrBusy):
		code = http.StatusConflict
	case errors.Is(err, ErrInvalid):
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
