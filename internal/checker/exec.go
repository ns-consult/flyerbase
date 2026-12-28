package checker

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// DefaultMaxJob caps a check's tar stream: the base's pack, the patch and
// the spec's files.
const DefaultMaxJob = 512 << 20

// Exec is the check executor in a sandbox pod. It answers POST /v1/check
// with one phase of a check at a time, each in a fresh directory under Dir.
// It rebuilds the base from the pack it gets, then runs with Checker the
// gates, on a hand-in or a fake, and answers with the verdict, or the tests a
// second time, or only the hidden tests, and answers with their report, or the
// spec's tests on the base, and answers with the card of those runs. It isolates
// nothing beyond what Checker does: the pod is the boundary, and it serves one
// phase of a check before it is discarded.
type Exec struct {
	Dir string
	// Checker runs the check. Its TempDir and Work are set for each check.
	Checker problems.Checker
	// MaxJob caps a request's body, in bytes; 0 means DefaultMaxJob.
	MaxJob int64
	// WarmCache is a build cache that the checks' own, at GoCache, starts
	// off with (LinkBuildCache). Without one, the first check compiles
	// everything it builds with, Go's library included.
	WarmCache, GoCache string

	mu   sync.Mutex
	warm bool // GoCache has been started off
}

// workDir is where in Dir a check has its checkout. Go's build cache goes by a
// package's directory too, so what one executor compiled is of use to another
// one with the same Dir (PhaseBuild).
const workDir = "src"

// Handler serves the executor's API.
func (e *Exec) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+CheckPath, e.serveCheck)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

// errJob marks a request the executor refuses before checking anything.
var errJob = errors.New("bad check request")

func (e *Exec) serveCheck(w http.ResponseWriter, req *http.Request) {
	if !e.mu.TryLock() {
		writeJSON(w, http.StatusConflict, response{Error: "a check is already running"})
		return
	}
	defer e.mu.Unlock()
	if e.WarmCache != "" && !e.warm {
		e.warm = true
		start := time.Now()
		n, err := LinkBuildCache(e.WarmCache, e.GoCache)
		if err != nil { // the check only takes longer
			slog.WarnContext(req.Context(), "warm build cache", "err", err)
		}
		slog.InfoContext(req.Context(), "warm build cache", "entries", n, "took", time.Since(start))
	}
	dir, err := os.MkdirTemp(e.Dir, "check-")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, response{Error: err.Error()})
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	limit := e.MaxJob
	if limit <= 0 {
		limit = DefaultMaxJob
	}
	in := filepath.Join(dir, "in")
	job, err := readJob(http.MaxBytesReader(w, req.Body, limit), in, e.GoCache)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, response{Error: err.Error()})
		return
	}
	res, err := e.check(req.Context(), dir, in, job)
	if err != nil {
		// Name the spec's files as the spec does, not where this check put
		// them.
		msg := strings.ReplaceAll(err.Error(), in+string(filepath.Separator), "")
		slog.WarnContext(req.Context(), "check", "phase", job.Phase, "err", msg)
		writeJSON(w, http.StatusInternalServerError, response{Error: msg, Kind: kindOf(err)})
		return
	}
	if job.Phase != PhaseBuild {
		writeJSON(w, http.StatusOK, res)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	if err := packBuildCache(w, e.GoCache); err != nil {
		slog.WarnContext(req.Context(), "send what was compiled", "err", err)
		panic(http.ErrAbortHandler) // half of it may have gone out, and looks whole otherwise
	}
}

func kindOf(err error) string {
	var he *problems.HoldoutError
	switch {
	case errors.As(err, &he):
		return kindHoldout
	case errors.Is(err, problems.ErrSpec):
		return kindSpec
	case errors.Is(err, problems.ErrEnvironment):
		return kindEnvironment
	}
	return ""
}

// check rebuilds the base in dir and runs the job's phase on it.
func (e *Exec) check(ctx context.Context, dir, in string, job request) (response, error) {
	repo, err := unpackBase(ctx, firstOf(e.Checker.Git, "git"), filepath.Join(dir, "repo"), filepath.Join(in, entryPack), job.Base)
	if err != nil {
		return response{}, err
	}
	spec, err := problems.Load(filepath.Join(in, filepath.FromSlash(job.Spec)))
	if err != nil {
		return response{}, err
	}
	c := e.Checker
	c.TempDir, c.Work = filepath.Join(dir, "tmp"), filepath.Join(e.Dir, workDir)
	if err := os.Mkdir(c.TempDir, 0o700); err != nil {
		return response{}, err
	}
	if job.Phase == PhaseBuild {
		if e.GoCache == "" {
			return response{}, errors.New("this executor doesn't know where go's build cache is")
		}
		return response{}, c.Compile(ctx, problems.SpecInput{Spec: spec, Repo: repo, Base: job.Base})
	}
	if job.Phase == PhaseSpec {
		card, skips, err := c.SpecBase(ctx, problems.SpecInput{Spec: spec, Repo: repo, Base: job.Base, Runs: job.Runs, Others: job.Others, Runner: "sandbox"})
		return response{Card: card, Skips: skips}, err
	}
	patch, err := os.ReadFile(filepath.Join(in, entryPatch))
	if err != nil {
		return response{}, err
	}
	input := problems.Input{Spec: spec, Repo: repo, Base: job.Base, Patch: patch, PullRequest: job.PullRequest, Runner: "sandbox",
		Protected: job.Protected, Fake: job.Phase == PhaseFake, MustsOnly: job.MustsOnly, RerunApart: job.RerunApart, SkipAnyway: job.SkipAnyway}
	switch job.Phase {
	case PhaseGates, PhaseFake:
		v, err := c.Check(ctx, input)
		return response{Verdict: v}, err
	case PhaseRerun:
		r, err := c.Rerun(ctx, input, job.Skipped)
		return response{Rerun: r}, err
	case PhaseCoverage:
		r, err := c.Coverage(ctx, input)
		return response{Coverage: r}, err
	}
	h, err := problems.LoadHoldout(filepath.Join(in, filepath.FromSlash(job.Holdout)))
	if err != nil {
		return response{}, err
	}
	input.Holdout = &h
	r, err := c.Holdout(ctx, input)
	return response{Report: r}, err
}

var commitRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// readJob writes a check's tar stream into in, but for what is for go's build
// cache, which goes there, and returns its job.json. Only the entries a check has
// are taken, as regular files, each once.
func readJob(r io.Reader, in, cache string) (request, error) {
	var job request
	seen := map[string]bool{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return request{}, fmt.Errorf("%w: %w", errJob, err)
		}
		name := hdr.Name
		top, _, _ := strings.Cut(name, "/")
		switch {
		case hdr.Typeflag != tar.TypeReg:
			return request{}, fmt.Errorf("%w: %s is not a regular file", errJob, name)
		case !filepath.IsLocal(filepath.FromSlash(name)) || path.Clean(name) != name:
			return request{}, fmt.Errorf("%w: entry %q", errJob, name)
		case name != entryJob && name != entryPack && name != entryPatch && top != dirSpec && top != dirHoldout && (top != dirCache || cache == ""),
			top == name && (top == dirSpec || top == dirHoldout || top == dirCache):
			return request{}, fmt.Errorf("%w: a check has no entry %s", errJob, name)
		case seen[name]:
			return request{}, fmt.Errorf("%w: %s comes twice", errJob, name)
		}
		seen[name] = true
		if top == dirCache {
			if err := addToBuildCache(cache, strings.TrimPrefix(name, dirCache+"/"), tr); err != nil {
				return request{}, fmt.Errorf("%w: %s: %w", errJob, name, err)
			}
			continue
		}
		if name == entryJob {
			dec := json.NewDecoder(io.LimitReader(tr, 1<<20))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&job); err != nil {
				return request{}, fmt.Errorf("%w: %s: %w", errJob, entryJob, err)
			}
			continue
		}
		p := filepath.Join(in, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return request{}, err
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return request{}, err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return request{}, fmt.Errorf("%w: %s: %w", errJob, name, err)
		}
	}
	return job, job.valid(seen)
}

// phases are the ones the executor knows.
var phases = []string{PhaseGates, PhaseRerun, PhaseHoldout, PhaseCoverage, PhaseBuild, PhaseSpec, PhaseFake}

// valid checks job.json against the entries that came with it. Only the
// holdout phase gets a holdout file at all, so no other pod ever holds
// hidden tests, and the phases that look at a spec's base get no hand-in.
func (job request) valid(seen map[string]bool) error {
	holdout := false
	for name := range seen {
		holdout = holdout || strings.HasPrefix(name, dirHoldout+"/")
	}
	base := job.Phase == PhaseBuild || job.Phase == PhaseSpec
	switch {
	case !seen[entryJob] || !seen[entryPack]:
		return fmt.Errorf("%w: a check needs %s and %s", errJob, entryJob, entryPack)
	case !slices.Contains(phases, job.Phase):
		return fmt.Errorf("%w: phase %q: want one of %s", errJob, job.Phase, strings.Join(phases, ", "))
	case !base && !seen[entryPatch]:
		return fmt.Errorf("%w: the %s phase needs %s", errJob, job.Phase, entryPatch)
	case base && seen[entryPatch]:
		return fmt.Errorf("%w: the %s phase checks no hand-in", errJob, job.Phase)
	case !commitRE.MatchString(job.Base):
		return fmt.Errorf("%w: base %q is not a commit id", errJob, job.Base)
	case !strings.HasPrefix(job.Spec, dirSpec+"/") || !seen[job.Spec]:
		return fmt.Errorf("%w: spec %q is not one of the spec's files", errJob, job.Spec)
	case job.Phase != PhaseHoldout && (job.Holdout != "" || holdout):
		return fmt.Errorf("%w: the %s phase runs without the holdout", errJob, job.Phase)
	case job.Phase == PhaseHoldout && (!strings.HasPrefix(job.Holdout, dirHoldout+"/") || !seen[job.Holdout]):
		return fmt.Errorf("%w: holdout %q is not one of the holdout's files", errJob, job.Holdout)
	case job.Phase != PhaseSpec && (job.Runs != 0 || job.Others != ""):
		return fmt.Errorf("%w: only the spec phase takes runs, and what the other tests do in them", errJob)
	case job.Phase != PhaseGates && job.RerunApart:
		return fmt.Errorf("%w: only the gates phase leaves the second run out", errJob)
	case job.Phase != PhaseGates && job.PullRequest:
		return fmt.Errorf("%w: only the gates phase takes a pull request", errJob)
	case job.Phase != PhaseRerun && len(job.Skipped) > 0:
		return fmt.Errorf("%w: only the rerun phase takes skipped tests", errJob)
	case job.Phase != PhaseFake && job.MustsOnly:
		return fmt.Errorf("%w: only the fake phase leaves out all but the must-pass tests", errJob)
	case job.Phase != PhaseFake && job.Phase != PhaseRerun && len(job.SkipAnyway) > 0:
		return fmt.Errorf("%w: only the fake and the rerun phase take tests that skip anyway", errJob)
	}
	return nil
}

// unpackBase makes a repository at repo from a pack that holds base, its
// tree and everything in it, and marks base shallow, since its history
// isn't there.
func unpackBase(ctx context.Context, git, repo, pack, base string) (string, error) {
	format := "sha1"
	if len(base) == 64 {
		format = "sha256"
	}
	if err := os.Mkdir(repo, 0o700); err != nil {
		return "", err
	}
	if _, err := gitIn(ctx, git, repo, nil, "init", "--quiet", "--object-format="+format); err != nil {
		return "", err
	}
	b, err := os.ReadFile(pack)
	if err != nil {
		return "", err
	}
	if _, err := gitIn(ctx, git, repo, b, "index-pack", "--stdin"); err != nil {
		return "", fmt.Errorf("the base's pack: %w", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "shallow"), []byte(base+"\n"), 0o600); err != nil {
		return "", err
	}
	if _, err := gitIn(ctx, git, repo, nil, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		return "", fmt.Errorf("the base's pack doesn't hold commit %s", base)
	}
	return repo, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
