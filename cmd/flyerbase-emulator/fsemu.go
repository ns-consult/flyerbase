package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// fsEmulator serves the Firestore emulator's HTTP routes on the same
// address as gRPC: loading rules and clearing documents, as
// @firebase/rules-unit-testing does.
type fsEmulator struct {
	api       *dataapi.API
	store     *projection.Store
	gw        *realtime.Gateway
	watched   *watchedRules
	manifests *dataapi.Manifests
	imported  bool
	rulesDir  string
}

func (e *fsEmulator) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/emulator/v1/") {
			e.serve(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (e *fsEmulator) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/emulator/v1/projects/") && strings.HasSuffix(path, ":securityRules"):
		e.putRules(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/emulator/v1/projects/") && strings.HasSuffix(path, "/databases/(default)/documents"):
		e.clearDocuments(w, r)
	default:
		fsError(w, http.StatusNotFound, "NOT_FOUND", "no such emulator route")
	}
}

func (e *fsEmulator) putRules(w http.ResponseWriter, r *http.Request) {
	if !e.imported {
		fsError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "this emulator was started with -rules: start it with -firestore-ruleset to load Firestore rules")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		fsError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the request body can't be read")
		return
	}
	content, err := rulesContent(body)
	if err != nil {
		fsError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	opts := firestore.DefaultOptions()
	opts.Source = "firestore.rules"
	res, err := firestore.Translate(content, opts)
	if err != nil {
		fsError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if err := res.WriteDir(e.rulesDir); err != nil {
		fsError(w, http.StatusInternalServerError, "INTERNAL", "the translated rules can't be written")
		return
	}
	if err := e.watched.take(r.Context(), e.rulesDir); err != nil {
		slog.Warn("the new rules can't be read, so the old ones stay", "err", err)
		fsError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if e.manifests != nil {
		if err := e.manifests.Refresh(r.Context()); err != nil {
			slog.Warn("can't take the new ruleset's manifest", "err", err)
		}
	}
	for _, is := range res.Report.Issues {
		if is.Severity == firestore.SevUntranslated || is.Severity == firestore.SevSkipped {
			slog.Warn("rules import: untranslated", "line", is.Line, "detail", is.Msg)
		}
	}
	if e.gw != nil {
		e.gw.RulesChanged()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
}

func rulesContent(body []byte) (string, error) {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	var payload struct {
		Rules *struct {
			Files []struct {
				Name    string `json:"name"`
				Content string `json:"content"`
			} `json:"files"`
		} `json:"rules"`
	}
	if err := dec.Decode(&payload); err != nil {
		return "", errors.New("the body is not JSON")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return "", errors.New("the body is not a single JSON value")
	}
	if payload.Rules == nil || len(payload.Rules.Files) != 1 {
		return "", errors.New("want exactly one rules file")
	}
	return payload.Rules.Files[0].Content, nil
}

func (e *fsEmulator) clearDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	who := dataapi.Principal{AuthType: event.AuthWorkload, ID: "emulator"}
	if e.api.Firestore == nil {
		who = dataapi.Principal{AuthType: event.AuthUser, ID: "owner", UID: "owner", Roles: []string{"admin"}}
	}
	for {
		if err := e.api.WaitStrong(ctx, ""); err != nil {
			fsError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		paths, err := e.store.LivePaths(ctx)
		if err != nil {
			fsError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		if len(paths) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
			return
		}
		if err := e.deletePaths(ctx, who, paths); err != nil {
			fsError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
	}
}

func (e *fsEmulator) deletePaths(ctx context.Context, who dataapi.Principal, paths []string) error {
	for len(paths) > 0 {
		n := min(len(paths), commitlog.MaxBatch)
		writes := make([]dataapi.BatchWrite, n)
		for i, p := range paths[:n] {
			writes[i] = dataapi.BatchWrite{Op: "delete", Path: p}
		}
		if _, err := e.api.Commit(ctx, who, dataapi.CommitRequest{Writes: writes}); err != nil {
			return err
		}
		paths = paths[n:]
	}
	return nil
}

func fsError(w http.ResponseWriter, code int, status, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": code, "message": msg, "status": status},
	})
}
