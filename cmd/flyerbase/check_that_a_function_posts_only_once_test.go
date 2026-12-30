package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/functions/conformance"
)

type postsOnceCheckResult struct {
	OK     bool
	Detail string
}

type postsOnceDelivery struct {
	ID                            string
	Type                          string
	Source                        string
	Subject                       string
	ContentType                   string
	AuthType, AuthID, Sensitivity string
	DryRun                        bool
	AfterBadData                  bool
	Attempt                       int
	Body                          []byte
}

type postsOnceMock struct {
	srv *httptest.Server

	mu         sync.Mutex
	badData    bool
	counts     map[string]int
	deliveries []postsOnceDelivery
	totalHits  atomic.Int64
	ledgerErrs []string
}

func newPostsOnceMock(t *testing.T, onEvent func(r *http.Request, d postsOnceDelivery) (skipWrite bool, status int)) *postsOnceMock {
	t.Helper()
	m := &postsOnceMock{counts: map[string]int{}}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.totalHits.Add(1)
		if r.Header.Get("ce-specversion") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var parsed any
		if err := json.Unmarshal(body, &parsed); err != nil {
			m.mu.Lock()
			m.badData = true
			m.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := r.Header.Get("ce-id")
		dryRun := r.Header.Get("ce-flyerbasedryrun") == "true"

		m.mu.Lock()
		afterBad := m.badData
		attempt := 0
		if !dryRun {
			m.counts[id]++
			attempt = m.counts[id]
		}
		d := postsOnceDelivery{
			ID:          id,
			Type:        r.Header.Get("ce-type"),
			Source:      r.Header.Get("ce-source"),
			Subject:     r.Header.Get("ce-subject"),
			ContentType: r.Header.Get("Content-Type"),
			AuthType:    r.Header.Get("ce-authtype"), AuthID: r.Header.Get("ce-authid"), Sensitivity: r.Header.Get("ce-sensitivity"),
			DryRun:       dryRun,
			AfterBadData: afterBad,
			Attempt:      attempt,
			Body:         body,
		}
		m.deliveries = append(m.deliveries, d)
		m.mu.Unlock()

		var skipWrite bool
		var status int
		if onEvent != nil {
			skipWrite, status = onEvent(r, d)
		}
		if skipWrite {
			return
		}
		if dryRun {
			if status == 0 {
				status = http.StatusOK
			}
			w.Header().Set("ce-specversion", "1.0")
			w.Header().Set("ce-id", id)
			w.Header().Set("ce-source", r.Header.Get("ce-source"))
			w.Header().Set("ce-subject", r.Header.Get("ce-subject"))
			w.Header().Set("ce-type", conformance.DryRunType)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"writes":[]}`))
			return
		}
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *postsOnceMock) recordLedgerErr(msg string) {
	m.mu.Lock()
	m.ledgerErrs = append(m.ledgerErrs, msg)
	m.mu.Unlock()
}

func (m *postsOnceMock) assertNoLedgerErrs(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	errs := slices.Clone(m.ledgerErrs)
	m.mu.Unlock()
	if len(errs) > 0 {
		t.Errorf("unexpected ledger responses: %s", strings.Join(errs, "; "))
	}
}

func (m *postsOnceMock) snapshotDeliveries() []postsOnceDelivery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.deliveries)
}

func postsOnceNewClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Timeout: 5 * time.Second, Transport: tr}
}

func postsOnceFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func postsOnceRand(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, 10000+rand.IntN(900000))
}

func postsOnceCallLedger(ctx context.Context, client *http.Client, method, ledgerAddr, target, key string, setKey bool, body []byte) (int, []byte, error) {
	var rdr io.Reader = http.NoBody
	if len(body) > 0 {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+ledgerAddr+target, rdr)
	if err != nil {
		return 0, nil, err
	}
	if setKey {
		req.Header.Set("Idempotency-Key", key)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}

func postsOnceCheck201(m *postsOnceMock, label string, status int, body []byte, err error) {
	if err != nil {
		m.recordLedgerErr(fmt.Sprintf("%s: %v", label, err))
		return
	}
	if status != http.StatusCreated {
		m.recordLedgerErr(fmt.Sprintf("%s: status %d, want 201", label, status))
		return
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil || len(obj) != 0 {
		m.recordLedgerErr(fmt.Sprintf("%s: body %q, want {}", label, string(body)))
	}
}

var postsOnceResultLineRE = regexp.MustCompile(`^(ok|FAIL)\s+([a-z0-9-]+)(?::\s*(.*))?$`)

func postsOnceParseOutput(out string) ([]string, map[string]postsOnceCheckResult) {
	var order []string
	res := map[string]postsOnceCheckResult{}
	for _, line := range strings.Split(out, "\n") {
		m := postsOnceResultLineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		name := m[2]
		order = append(order, name)
		res[name] = postsOnceCheckResult{
			OK:     m[1] == "ok",
			Detail: strings.TrimSpace(m[3]),
		}
	}
	return order, res
}

var (
	postsOnceBaseOrder    = []string{"accepts", "redelivery", "dry-run", "not-a-cloudevent", "bad-data"}
	postsOnceOutsideOrder = []string{"accepts", "redelivery", "dry-run", "not-a-cloudevent", "bad-data", "posts-once", "dry-run-posts-nothing"}
)

func postsOnceRunQuiet(args ...string) (string, error) {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = devNull.Close() }()
	prev := os.Stderr
	os.Stderr = devNull
	defer func() { os.Stderr = prev }()
	var out strings.Builder
	err = functionsCmd(args, &out)
	return out.String(), err
}

func postsOnceAssertAll7Pass(t *testing.T, out string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("expected conformance to pass, got err %v\noutput:\n%s", err, out)
	}
	order, res := postsOnceParseOutput(out)
	if !slices.Equal(order, postsOnceOutsideOrder) {
		t.Fatalf("check order = %v, want %v\noutput:\n%s", order, postsOnceOutsideOrder, out)
	}
	for _, name := range postsOnceOutsideOrder {
		if !res[name].OK {
			t.Errorf("check %s failed: %s\noutput:\n%s", name, res[name].Detail, out)
		}
	}
	if !strings.Contains(out, "7 checks passed") {
		t.Errorf("expected \"7 checks passed\" in output:\n%s", out)
	}
}

func postsOnceAssertOnlyFailed(t *testing.T, out string, err error, wantFailed string) string {
	t.Helper()
	if err == nil {
		t.Fatalf("expected conformance error when %s fails\noutput:\n%s", wantFailed, out)
	}
	order, res := postsOnceParseOutput(out)
	if !slices.Equal(order, postsOnceOutsideOrder) {
		t.Fatalf("check order = %v, want %v\noutput:\n%s", order, postsOnceOutsideOrder, out)
	}
	for _, name := range postsOnceOutsideOrder {
		if name == wantFailed {
			if res[name].OK {
				t.Fatalf("expected %s to FAIL, but it passed\noutput:\n%s", wantFailed, out)
			}
			continue
		}
		if !res[name].OK {
			t.Errorf("check %s failed unexpectedly: %s\noutput:\n%s", name, res[name].Detail, out)
		}
	}
	return res[wantFailed].Detail
}

func postsOnceWriteEventFile(t *testing.T, dir, name string, ev *event.Event) string {
	t.Helper()
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestPostsOnceDemo is shown to whoever approves the change. It prints the
// same text on every run: ephemeral addresses are shown as in the brief.
func TestPostsOnceDemo(t *testing.T) {
	client := postsOnceNewClient(t)

	goodAddr := postsOnceFreeAddr(t)
	good := newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
		if d.DryRun {
			return false, 0
		}
		_, _, _ = postsOnceCallLedger(r.Context(), client, http.MethodPost, goodAddr, "/payments", d.ID+"-1", true, []byte(`{"amount":100}`))
		return false, 0
	})

	badAddr := postsOnceFreeAddr(t)
	bad := newPostsOnceMock(t, func(r *http.Request, _ postsOnceDelivery) (bool, int) {
		_, _, _ = postsOnceCallLedger(r.Context(), client, http.MethodPost, badAddr, "/payments", "", false, []byte(`{"amount":100}`))
		return false, 0
	})

	show := func(heading, addr, fnURL string) (string, error) {
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, fnURL)
		text := out
		if err != nil {
			first, _, _ := strings.Cut(err.Error(), "\n")
			text += first + "\n"
		}
		text = strings.ReplaceAll(text, addr, "127.0.0.1:9099")
		text = strings.ReplaceAll(text, fnURL, "http://localhost:8081/")
		fmt.Printf("# %s\n$ flyerbase functions conformance -outside 127.0.0.1:9099 http://localhost:8081/\n%s\n", heading, text)
		return out, err
	}

	outGood, errGood := show("A function that sends a stable Idempotency-Key and skips posting in a dry run:", goodAddr, good.srv.URL)
	postsOnceAssertAll7Pass(t, outGood, errGood)

	outBad, errBad := show("A function that omits Idempotency-Key and posts during a dry run:", badAddr, bad.srv.URL)
	if errBad == nil {
		t.Fatalf("expected failing conformance for bad function\noutput:\n%s", outBad)
	}
	order, res := postsOnceParseOutput(outBad)
	if !slices.Equal(order, postsOnceOutsideOrder) {
		t.Fatalf("bad function check order = %v, want %v\noutput:\n%s", order, postsOnceOutsideOrder, outBad)
	}
	for _, name := range postsOnceBaseOrder {
		if !res[name].OK {
			t.Errorf("bad function unexpectedly failed %s: %s", name, res[name].Detail)
		}
	}
	if res["posts-once"].OK || res["posts-once"].Detail == "" {
		t.Errorf("bad function should fail posts-once with a detail, got %+v", res["posts-once"])
	}
	if res["dry-run-posts-nothing"].OK || res["dry-run-posts-nothing"].Detail == "" {
		t.Errorf("bad function should fail dry-run-posts-nothing with a detail, got %+v", res["dry-run-posts-nothing"])
	}
}

func TestPostsOnceConformingAndLedger(t *testing.T) {
	t.Run("all-four-methods-and-ledger-201", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(method, func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("entries")
				var body []byte
				if method != http.MethodDelete {
					body = []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("val")))
				}
				var m *postsOnceMock
				m = newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
					if d.DryRun {
						return false, 0
					}
					st, rb, err := postsOnceCallLedger(context.Background(), client, method, addr, path, d.ID+"-1", true, body)
					postsOnceCheck201(m, method+" "+path, st, rb, err)
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				postsOnceAssertAll7Pass(t, out, err)
				m.assertNoLedgerErrs(t)

				// Listener is closed when conformance returns.
				ln, err := net.Listen("tcp", addr)
				if err != nil {
					t.Errorf("ledger address %s still bound after conformance returned: %v", addr, err)
				} else {
					_ = ln.Close()
				}
			})
		}
	})

	t.Run("other-methods-answered-and-ignored", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		readPath := "/" + postsOnceRand("lookup")
		payPath := "/" + postsOnceRand("pay")
		payBody := []byte(fmt.Sprintf(`{"item":%q}`, postsOnceRand("item")))
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			for _, meth := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
				// Use same key as the POST on GET and no key on HEAD/OPTIONS to ensure non-posting methods never count or clash.
				useKey := meth == http.MethodGet
				st, _, err := postsOnceCallLedger(context.Background(), client, meth, addr, readPath, d.ID+"-1", useKey, nil)
				if err != nil || st < 200 || st > 299 {
					m.recordLedgerErr(fmt.Sprintf("%s %s: status=%d err=%v", meth, readPath, st, err))
				}
			}
			if d.DryRun {
				return false, 0
			}
			st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, payPath, d.ID+"-1", true, payBody)
			postsOnceCheck201(m, "POST "+payPath, st, rb, err)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)
	})

	t.Run("multiple-distinct-postings-and-crash-recovery", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("debit")
		p2 := "/" + postsOnceRand("credit")
		b1 := []byte(fmt.Sprintf(`{"a":%q}`, postsOnceRand("d")))
		b2 := []byte(fmt.Sprintf(`{"b":%q}`, postsOnceRand("c")))
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			st, rb, err := postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, p1, d.ID+"-debit", true, b1)
			if err != nil {
				// Delivery 1 broken off before second posting.
				return true, 0
			}
			postsOnceCheck201(m, "POST "+p1, st, rb, nil)
			if d.AfterBadData && d.Attempt == 1 {
				return true, 0
			}
			if r.Context().Err() != nil {
				return true, 0
			}
			st, rb, err = postsOnceCallLedger(r.Context(), client, http.MethodPut, addr, p2, d.ID+"-credit", true, b2)
			if err != nil {
				return true, 0
			}
			postsOnceCheck201(m, "PUT "+p2, st, rb, nil)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)
	})

	t.Run("two-identical-postings-within-one-delivery-allowed", func(t *testing.T) {
		// Sending the exact same posting twice in a single delivery under two distinct
		// stable keys (id-1, id-2) has 2 total keys and 2 keys within a single delivery,
		// so it must pass.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("line")
		body := []byte(fmt.Sprintf(`{"sku":%q,"qty":1}`, postsOnceRand("sku")))
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			st, rb, err := postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, path, d.ID+"-1", true, body)
			if err != nil {
				return true, 0
			}
			postsOnceCheck201(m, "first", st, rb, nil)
			if d.AfterBadData && d.Attempt == 1 {
				// Simulate crashing after the first posting on step 1.
				return true, 0
			}
			st, rb, err = postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, path, d.ID+"-2", true, body)
			if err != nil {
				return true, 0
			}
			postsOnceCheck201(m, "second", st, rb, nil)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)
	})

	t.Run("concurrent-postings-on-redelivery", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("conc-a")
		p2 := "/" + postsOnceRand("conc-b")
		b1 := []byte(fmt.Sprintf(`{"k":%q}`, postsOnceRand("a")))
		b2 := []byte(fmt.Sprintf(`{"k":%q}`, postsOnceRand("b")))
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			if d.AfterBadData && d.Attempt == 1 {
				st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p1, d.ID+"-a", true, b1)
				postsOnceCheck201(m, "a", st, rb, err)
				return false, 0
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p1, d.ID+"-a", true, b1)
				postsOnceCheck201(m, "a", st, rb, err)
			}()
			go func() {
				defer wg.Done()
				st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p2, d.ID+"-b", true, b2)
				postsOnceCheck201(m, "b", st, rb, err)
			}()
			wg.Wait()
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)
	})

	t.Run("nothing-on-second-and-third-delivery-is-fine", func(t *testing.T) {
		for _, postThroughAttempt := range []int{1, 2} {
			t.Run(fmt.Sprintf("stops-after-%d", postThroughAttempt), func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("dedup")
				body := []byte(fmt.Sprintf(`{"n":%q}`, postsOnceRand("v")))
				var m *postsOnceMock
				m = newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
					if d.DryRun {
						return false, 0
					}
					if d.Attempt <= postThroughAttempt {
						st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, d.ID+"-1", true, body)
						postsOnceCheck201(m, "dedup", st, rb, err)
					}
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				postsOnceAssertAll7Pass(t, out, err)
				m.assertNoLedgerErrs(t)
			})
		}
	})
}

func TestPostsOnceBreaksOffFirstDelivery(t *testing.T) {
	t.Run("breaks-at-first-posting-not-on-get-and-delivers-twice-more-to-end", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		readPath := "/" + postsOnceRand("check")
		payPath := "/" + postsOnceRand("pay")
		payBody := []byte(fmt.Sprintf(`{"order":%q}`, postsOnceRand("ord")))

		var getAliveOnFirst atomic.Bool
		var brokenOnFirst atomic.Bool
		var completedFull atomic.Int32
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			// GET before the first posting must not break delivery 1 off.
			st, _, err := postsOnceCallLedger(r.Context(), client, http.MethodGet, addr, readPath, "", false, nil)
			if err != nil || st < 200 || st > 299 {
				m.recordLedgerErr(fmt.Sprintf("GET %s: status=%d err=%v", readPath, st, err))
			}
			if d.AfterBadData && d.Attempt == 1 {
				if r.Context().Err() == nil {
					getAliveOnFirst.Store(true)
				}
				st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, payPath, d.ID+"-1", true, payBody)
				postsOnceCheck201(m, "step1 POST", st, rb, err)
				// Wait for conformance to break off delivery 1 instead of answering 204.
				select {
				case <-r.Context().Done():
					brokenOnFirst.Store(true)
					return true, 0
				case <-time.After(2 * time.Second):
					return false, http.StatusNoContent
				}
			}
			st, rb, err := postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, payPath, d.ID+"-1", true, payBody)
			postsOnceCheck201(m, fmt.Sprintf("attempt %d POST", d.Attempt), st, rb, err)
			if d.AfterBadData && r.Context().Err() == nil {
				completedFull.Add(1)
			}
			return false, 0
		})

		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)

		if !getAliveOnFirst.Load() {
			t.Error("delivery 1 was broken off before its first posting (during GET)")
		}
		if !brokenOnFirst.Load() {
			t.Error("delivery 1 was not broken off at its first posting")
		}
		if got := completedFull.Load(); got != 2 {
			t.Errorf("expected 2 full deliveries after step 1, got %d", got)
		}
		// Count total deliveries of the posts-once event and verify fresh IDs without -event too.
		earlierIDs := map[string]bool{}
		var stepIDs []string
		var dryIDs []string
		for _, d := range m.snapshotDeliveries() {
			if !d.AfterBadData {
				earlierIDs[d.ID] = true
				continue
			}
			if d.DryRun {
				dryIDs = append(dryIDs, d.ID)
				continue
			}
			stepIDs = append(stepIDs, d.ID)
		}
		if len(stepIDs) != 3 {
			t.Errorf("expected 3 deliveries for posts-once (step 1 + two in step 2), got %d (%v)", len(stepIDs), stepIDs)
		} else {
			if stepIDs[0] == "" || stepIDs[0] != stepIDs[1] || stepIDs[1] != stepIDs[2] {
				t.Errorf("step 1 and 2 must share one non-empty event id, got %v", stepIDs)
			}
			if earlierIDs[stepIDs[0]] {
				t.Errorf("posts-once reused an earlier check's event id %q", stepIDs[0])
			}
		}
		if len(dryIDs) != 1 || dryIDs[0] == "" || earlierIDs[dryIDs[0]] || (len(stepIDs) > 0 && dryIDs[0] == stepIDs[0]) {
			t.Errorf("dry-run-posts-nothing must use a fresh event id distinct from earlier checks and posts-once, got %v (step12=%v, earlier=%v)", dryIDs, stepIDs, earlierIDs)
		}
	})

	t.Run("step1-posting-is-recorded-even-when-client-aborts-on-breakoff", func(t *testing.T) {
		// Delivery 1 sends keyA with r.Context() (which may abort when delivery 1 breaks off).
		// Deliveries 2 and 3 both send keyB (consistent with each other, different from keyA).
		// posts-once must STILL fail, proving step 1's posting was taken.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("charge")
		body := []byte(fmt.Sprintf(`{"charge":%q}`, postsOnceRand("ch")))
		keyA := postsOnceRand("keyA")
		keyB := postsOnceRand("keyB")

		m := newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			key := d.ID + "-1"
			if d.AfterBadData {
				if d.Attempt == 1 {
					key = keyA
				} else {
					key = keyB
				}
			}
			_, _, err := postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, path, key, true, body)
			if err != nil {
				return true, 0
			}
			return false, 0
		})

		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if detail == "" {
			t.Errorf("posts-once failed with empty detail:\n%s", out)
		}
	})

	t.Run("breaks-off-on-put-patch-delete-too", func(t *testing.T) {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(method, func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("mut")
				var body []byte
				if method != http.MethodDelete {
					body = []byte(fmt.Sprintf(`{"m":%q}`, postsOnceRand("m")))
				}
				var broken atomic.Bool
				m := newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
					if d.DryRun {
						return false, 0
					}
					_, _, _ = postsOnceCallLedger(context.Background(), client, method, addr, path, d.ID+"-1", true, body)
					if d.AfterBadData && d.Attempt == 1 {
						select {
						case <-r.Context().Done():
							broken.Store(true)
							return true, 0
						case <-time.After(2 * time.Second):
							return false, http.StatusNoContent
						}
					}
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				postsOnceAssertAll7Pass(t, out, err)
				if !broken.Load() {
					t.Errorf("delivery 1 was not broken off on first %s posting", method)
				}
			})
		}
	})
}

func postsOnceContainsAnyCI(s string, subs ...string) bool {
	low := strings.ToLower(s)
	for _, sub := range subs {
		if strings.Contains(low, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

func TestPostsOnceDetectsIdempotencyFaults(t *testing.T) {
	for _, kind := range []string{"distinct-header-bytes", "distinct-body-bytes"} {
		t.Run(kind, func(t *testing.T) {
			addr := postsOnceFreeAddr(t)
			client := postsOnceNewClient(t)
			path := "/" + postsOnceRand("entry")
			token := postsOnceRand("receipt")
			m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
				if !d.AfterBadData || d.DryRun {
					return false, 0
				}
				key := d.ID + "-1"
				body := fmt.Sprintf(`{"ref":%q,"value":1}`, token)
				if d.Attempt >= 2 {
					switch kind {
					case "distinct-header-bytes":
						// HTTP strips spaces and tabs around header values. A nonbreaking
						// space survives that parsing and is part of the ledger key.
						key += "\u00a0"
					case "distinct-body-bytes":
						body = fmt.Sprintf(`{ "value": 1, "ref": %q }`, token)
					}
				}
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, key, true, []byte(body))
				return false, 0
			})
			out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
			detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
			if !postsOnceContainsAnyCI(detail, "posting", path, "POST", "delivery", "#") || !postsOnceContainsAnyCI(detail, "key", "body", "payload", "bytes") {
				t.Errorf("missing posting or reason in %q", detail)
			}
		})
	}

	t.Run("missing-idempotency-key-all-methods", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			method string
			setHdr bool
		}{
			{"POST", http.MethodPost, false},
			{"PUT", http.MethodPut, false},
			{"PATCH", http.MethodPatch, false},
			{"DELETE", http.MethodDelete, false},
			{"empty-header", http.MethodPost, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("nokey")
				var body []byte
				if tc.method != http.MethodDelete {
					body = []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
				}
				m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
					if d.DryRun {
						return false, 0
					}
					_, _, _ = postsOnceCallLedger(context.Background(), client, tc.method, addr, path, "", tc.setHdr, body)
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
				if !postsOnceContainsAnyCI(detail, path, tc.method, "posting", "delivery", "#") {
					t.Errorf("%s: detail %q should say which posting failed", tc.name, detail)
				}
				if !postsOnceContainsAnyCI(detail, "idempotency", "key") {
					t.Errorf("%s: detail %q should explain missing Idempotency-Key", tc.name, detail)
				}
			})
		}
	})

	t.Run("missing-key-on-second-posting-names-second", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("first")
		p2 := "/" + postsOnceRand("second")
		b1 := []byte(fmt.Sprintf(`{"step":1,"id":%q}`, postsOnceRand("a")))
		b2 := []byte(fmt.Sprintf(`{"step":2,"id":%q}`, postsOnceRand("b")))
		m := newPostsOnceMock(t, func(r *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			if _, _, err := postsOnceCallLedger(r.Context(), client, http.MethodPost, addr, p1, d.ID+"-1", true, b1); err != nil {
				return true, 0
			}
			if d.AfterBadData && d.Attempt == 1 {
				return true, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPatch, addr, p2, "", false, b2)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, p2, "PATCH", "2") {
			t.Errorf("detail %q should identify the second posting (%s / PATCH / 2)", detail, p2)
		}
		if !postsOnceContainsAnyCI(detail, "idempotency", "key") {
			t.Errorf("detail %q should explain missing Idempotency-Key", detail)
		}
	})

	t.Run("same-key-different-method", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("meth")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
		key := postsOnceRand("k-meth")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := d.ID + "-1"
			meth := http.MethodPost
			if d.AfterBadData {
				k = key
				if d.Attempt >= 2 {
					meth = http.MethodPut
				}
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, meth, addr, path, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, key, path, "PUT", "POST", "posting", "delivery") {
			t.Errorf("detail %q should identify the posting or key", detail)
		}
		if !postsOnceContainsAnyCI(detail, "method", "differ", "another", "other", "mismatch", "conflict", "reuse", "same key", "changed", "before") {
			t.Errorf("detail %q should say why (same key with different method)", detail)
		}
	})

	t.Run("same-key-different-path", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("addrA")
		p2 := "/" + postsOnceRand("addrB")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
		key := postsOnceRand("k-path")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := d.ID + "-1"
			target := p1
			if d.AfterBadData {
				k = key
				if d.Attempt >= 2 {
					target = p2
				}
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, target, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, key, p2, p1, "POST", "posting", "delivery") {
			t.Errorf("detail %q should identify the posting or key", detail)
		}
		if !postsOnceContainsAnyCI(detail, "address", "path", "url", "uri", "target", "differ", "another", "other", "mismatch", "conflict", "reuse", "same key", "changed") {
			t.Errorf("detail %q should say why (same key with different address)", detail)
		}
	})

	t.Run("same-key-different-query", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		base := "/" + postsOnceRand("qpath")
		q1 := base + "?acct=" + postsOnceRand("a")
		q2 := base + "?acct=" + postsOnceRand("b")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
		key := postsOnceRand("k-query")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := d.ID + "-1"
			target := q1
			if d.AfterBadData {
				k = key
				if d.Attempt >= 2 {
					target = q2
				}
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, target, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if detail == "" {
			t.Errorf("expected non-empty detail for same key with different query")
		}
	})

	t.Run("same-key-different-body", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("body")
		b1 := []byte(fmt.Sprintf(`{"amount":%d}`, 100+rand.IntN(500)))
		b2 := []byte(fmt.Sprintf(`{"amount":%d}`, 700+rand.IntN(500)))
		key := postsOnceRand("k-body")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := d.ID + "-1"
			body := b1
			if d.AfterBadData {
				k = key
				if d.Attempt >= 2 {
					body = b2
				}
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, key, path, "POST", "posting", "delivery") {
			t.Errorf("detail %q should identify the posting or key", detail)
		}
		if !postsOnceContainsAnyCI(detail, "body", "payload", "content", "differ", "another", "other", "mismatch", "conflict", "reuse", "same key", "changed") {
			t.Errorf("detail %q should say why (same key with different body)", detail)
		}
	})

	t.Run("same-key-reused-for-two-postings-in-one-delivery", func(t *testing.T) {
		// Classic bug: using ce-id alone as Idempotency-Key for two different postings.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("debit")
		p2 := "/" + postsOnceRand("credit")
		b1 := []byte(`{"side":"debit"}`)
		b2 := []byte(`{"side":"credit"}`)
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p1, d.ID, true, b1)
			if d.AfterBadData && d.Attempt == 1 {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p2, d.ID, true, b2)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, p2, p1, "POST", "posting", "delivery", "key") {
			t.Errorf("detail %q should identify the conflicting posting", detail)
		}
	})

	t.Run("same-posting-under-new-key-each-delivery", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("randkey")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("same")))
		var seq atomic.Int64
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := fmt.Sprintf("rand-%d-%s", seq.Add(1), postsOnceRand("k"))
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, path, "POST", "posting", "delivery", "rand-") {
			t.Errorf("detail %q should identify the posting", detail)
		}
		if !postsOnceContainsAnyCI(detail, "key", "more", "different", "another", "new", "before", "delivery") {
			t.Errorf("detail %q should say why", detail)
		}
	})

	t.Run("same-posting-two-keys-then-nothing-on-last-delivery", func(t *testing.T) {
		// Delivery 1 sends k1, delivery 2 sends k2 (same posting), delivery 3 sends nothing.
		// Only rule 3 (more keys than within a single delivery) catches this; rule 4 does not fire.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("twokeys")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("same")))
		k1 := postsOnceRand("k1")
		k2 := postsOnceRand("k2")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			if !d.AfterBadData {
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, d.ID+"-1", true, body)
				return false, 0
			}
			switch d.Attempt {
			case 1:
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k1, true, body)
			case 2:
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k2, true, body)
			}
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, path, k2, k1, "POST", "posting", "delivery") {
			t.Errorf("detail %q should identify the posting", detail)
		}
		if !postsOnceContainsAnyCI(detail, "key", "more", "different", "another", "multiple", "single", "delivery") {
			t.Errorf("detail %q should say why (more keys than within one delivery)", detail)
		}
	})

	t.Run("two-identical-postings-per-delivery-with-three-total-keys", func(t *testing.T) {
		// Delivery 1 sends k1; deliveries 2 and 3 send k2 and k3 (all identical postings).
		// Max keys within a single delivery is 2, total keys is 3 (> 2), and delivery 3 has no new key.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("threekeys")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("dup")))
		k1 := postsOnceRand("k1")
		k2 := postsOnceRand("k2")
		k3 := postsOnceRand("k3")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			if !d.AfterBadData {
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, d.ID+"-1", true, body)
				return false, 0
			}
			if d.Attempt == 1 {
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k1, true, body)
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k2, true, body)
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k3, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if detail == "" {
			t.Errorf("expected non-empty detail when 3 keys exceed max 2 in a single delivery")
		}
	})

	t.Run("last-delivery-brings-unseen-key-with-unique-body", func(t *testing.T) {
		// Each delivery has a unique body AND unique key, so rules 2 and 3 do not fire.
		// Only rule 4 (last delivery brought a key not seen before) catches this.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("freshbody")
		k3 := postsOnceRand("lastkey")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			k := fmt.Sprintf("%s-%d", d.ID, d.Attempt)
			if d.AfterBadData && d.Attempt == 3 {
				k = k3
			}
			body := []byte(fmt.Sprintf(`{"attempt":%d,"nonce":%q}`, d.Attempt, postsOnceRand("n")))
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, k, true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, k3, path, "POST", "last", "delivery", "3", "posting") {
			t.Errorf("detail %q should identify the posting or new key %s", detail, k3)
		}
		if !postsOnceContainsAnyCI(detail, "new", "before", "earlier", "previous", "unseen", "unknown", "last", "not seen", "wasn't", "was not", "unexpected", "extra", "key") {
			t.Errorf("detail %q should explain why (new key in last delivery)", detail)
		}
	})

	t.Run("last-delivery-adds-extra-key-after-two-good-keys", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		p1 := "/" + postsOnceRand("p1")
		p2 := "/" + postsOnceRand("p2")
		p3 := "/" + postsOnceRand("p3")
		k3 := postsOnceRand("extra-key")
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p1, d.ID+"-1", true, []byte(`{"n":1}`))
			if d.AfterBadData && d.Attempt == 1 {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p2, d.ID+"-2", true, []byte(`{"n":2}`))
			if d.AfterBadData && d.Attempt == 3 {
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, p3, k3, true, []byte(`{"n":3}`))
			}
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
		if !postsOnceContainsAnyCI(detail, k3, p3, "last", "3", "posting", "delivery") {
			t.Errorf("detail %q should identify the extra third posting (%s / %s)", detail, p3, k3)
		}
	})

	t.Run("nothing-posted-at-all", func(t *testing.T) {
		for _, mode := range []string{"silent", "only-get", "only-during-earlier-checks"} {
			t.Run(mode, func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("noop")
				m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
					if d.DryRun {
						return false, 0
					}
					switch mode {
					case "only-get":
						_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodGet, addr, path, "", false, nil)
						_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodHead, addr, path, "", false, nil)
					case "only-during-earlier-checks":
						if !d.AfterBadData {
							_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, d.ID+"-1", true, []byte(`{"early":true}`))
						}
					}
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				detail := postsOnceAssertOnlyFailed(t, out, err, "posts-once")
				if !postsOnceContainsAnyCI(detail, "nothing", "no posting", "no request", "no write", "no call", "zero", "0 posting", "none", "didn't post", "did not post", "never post", "not post") {
					t.Errorf("%s: detail %q should say that nothing was posted", mode, detail)
				}
			})
		}
	})
}

func TestPostsOnceDryRunPostsNothing(t *testing.T) {
	t.Run("only-dry-run-posted", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("dryonly")
		var recorded atomic.Bool
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.AfterBadData && d.DryRun {
				status, _, err := postsOnceCallLedger(context.Background(), client, http.MethodPatch, addr, path, d.ID+"-1", true, []byte(`{"dry":true}`))
				recorded.Store(err == nil && status == http.StatusCreated)
			}
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		order, res := postsOnceParseOutput(out)
		if err == nil || !recorded.Load() || !slices.Equal(order, postsOnceOutsideOrder) {
			t.Fatalf("want both failures and a recorded dry-run posting: %v\n%s", err, out)
		}
		for _, name := range postsOnceBaseOrder {
			if !res[name].OK {
				t.Errorf("earlier check %s failed: %s", name, out)
			}
		}
		for _, name := range []string{"posts-once", "dry-run-posts-nothing"} {
			if res[name].OK || res[name].Detail == "" {
				t.Errorf("want independent failure of %s: %s", name, out)
			}
		}
	})

	t.Run("fails-when-dry-run-posts-any-write-method", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(method, func(t *testing.T) {
				addr := postsOnceFreeAddr(t)
				client := postsOnceNewClient(t)
				path := "/" + postsOnceRand("dry")
				var body []byte
				if method != http.MethodDelete {
					body = []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
				}
				m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
					// Sends a valid Idempotency-Key even on dry run; dry-run-posts-nothing must still fail.
					_, _, _ = postsOnceCallLedger(context.Background(), client, method, addr, path, d.ID+"-1", true, body)
					return false, 0
				})
				out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
				detail := postsOnceAssertOnlyFailed(t, out, err, "dry-run-posts-nothing")
				if detail == "" {
					t.Errorf("%s: dry-run-posts-nothing failed with empty detail", method)
				}
			})
		}
	})

	t.Run("allows-get-during-dry-run", func(t *testing.T) {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		readPath := "/" + postsOnceRand("read")
		payPath := "/" + postsOnceRand("pay")
		payBody := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
		var dryRunRead atomic.Bool
		var m *postsOnceMock
		m = newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				st, _, err := postsOnceCallLedger(context.Background(), client, http.MethodGet, addr, readPath, "", false, nil)
				if err != nil || st < 200 || st > 299 {
					m.recordLedgerErr(fmt.Sprintf("dry-run GET: status=%d err=%v", st, err))
				}
				if d.AfterBadData {
					dryRunRead.Store(true)
				}
				return false, 0
			}
			st, rb, err := postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, payPath, d.ID+"-1", true, payBody)
			postsOnceCheck201(m, "pay", st, rb, err)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		m.assertNoLedgerErrs(t)
		if !dryRunRead.Load() {
			t.Error("expected dry-run-posts-nothing to deliver a dry-run event after bad-data")
		}
	})

	t.Run("catches-dry-run-post-even-when-function-dedups-by-id-first", func(t *testing.T) {
		// This function caches processed ce-ids and skips already-seen ids BEFORE checking dry-run,
		// and forgets to skip posting during dry-run. It only fails dry-run-posts-nothing if step 3
		// sends a fresh ce-id that wasn't used in step 1/2 or earlier checks.
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("dedup-dry")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))
		var mu sync.Mutex
		seen := map[string]bool{}
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			mu.Lock()
			already := seen[d.ID]
			seen[d.ID] = true
			mu.Unlock()
			if already {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, path, d.ID+"-1", true, body)
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		detail := postsOnceAssertOnlyFailed(t, out, err, "dry-run-posts-nothing")
		if detail == "" {
			t.Error("dry-run-posts-nothing failed with empty detail")
		}
	})
}

func TestPostsOnceCustomEventAndUniqueIDs(t *testing.T) {
	dir := t.TempDir()
	wantTopic := postsOnceRand("payments")
	wantToken := postsOnceRand("tok")
	wantSource := "//flyerbase/projects/" + postsOnceRand("proj") + "/envs/test/topics/" + wantTopic
	wantSubject := "topics/" + wantTopic
	customEv, err := event.New(event.TopicPublished, wantSubject, event.Origin{
		Source: wantSource, AuthType: event.AuthUser, AuthID: postsOnceRand("user"), Sensitivity: event.Internal,
	}, map[string]any{"topic": wantTopic, "token": wantToken})
	if err != nil {
		t.Fatal(err)
	}
	fileID := customEv.ID
	evPath := postsOnceWriteEventFile(t, dir, "custom-event.json", customEv)

	addr := postsOnceFreeAddr(t)
	client := postsOnceNewClient(t)
	payPath := "/" + postsOnceRand("ledger")

	makeHandler := func(ledgerAddr string) func(*http.Request, postsOnceDelivery) (bool, int) {
		return func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			// Do nothing on the default document.v1.created event; only post for our custom topic event.
			if d.Type != event.TopicPublished || d.Subject != wantSubject || d.Source != wantSource {
				return false, 0
			}
			var payload map[string]any
			if err := json.Unmarshal(d.Body, &payload); err != nil || payload["token"] != wantToken {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, ledgerAddr, payPath, d.ID+"-1", true, d.Body)
			return false, 0
		}
	}

	// Without -event, this function does nothing with the default event, so posts-once fails.
	mDefault := newPostsOnceMock(t, makeHandler(addr))
	outDefault, errDefault := postsOnceRunQuiet("conformance", "-outside", addr, mDefault.srv.URL)
	postsOnceAssertOnlyFailed(t, outDefault, errDefault, "posts-once")

	// With -event, the custom event is delivered and all 7 checks pass.
	addr1 := postsOnceFreeAddr(t)
	m1 := newPostsOnceMock(t, makeHandler(addr1))
	out1, err1 := postsOnceRunQuiet("conformance", "-outside", addr1, "-event", evPath, m1.srv.URL)
	postsOnceAssertAll7Pass(t, out1, err1)

	collectStepIDs := func(t *testing.T, deliveries []postsOnceDelivery) (earlier map[string]bool, step12ID string, step3ID string) {
		t.Helper()
		earlier = map[string]bool{}
		var postIDs []string
		var dryIDs []string
		for _, d := range deliveries {
			var payload map[string]any
			if d.Type != customEv.Type || d.Source != wantSource || d.Subject != wantSubject || d.AuthType != string(customEv.AuthType) || d.AuthID != customEv.AuthID || d.Sensitivity != string(customEv.Sensitivity) || json.Unmarshal(d.Body, &payload) != nil || payload["token"] != wantToken || payload["topic"] != wantTopic {
				t.Errorf("custom event changed during delivery %q (dry=%t, after bad data=%t): type=%q subject=%q auth=%q/%q sensitivity=%q body=%s", d.ID, d.DryRun, d.AfterBadData, d.Type, d.Subject, d.AuthType, d.AuthID, d.Sensitivity, d.Body)
			}
			if !d.AfterBadData {
				earlier[d.ID] = true
				continue
			}
			if d.DryRun {
				dryIDs = append(dryIDs, d.ID)
				if d.Type != event.TopicPublished || d.Source != wantSource || d.Subject != wantSubject {
					t.Errorf("step 3 delivery attributes = (%q, %q, %q), want (%q, %q, %q)", d.Type, d.Source, d.Subject, event.TopicPublished, wantSource, wantSubject)
				}
				var payload map[string]any
				if err := json.Unmarshal(d.Body, &payload); err != nil || payload["token"] != wantToken {
					t.Errorf("step 3 delivery body = %s, want token %q", d.Body, wantToken)
				}
				continue
			}
			postIDs = append(postIDs, d.ID)
			if d.Type != event.TopicPublished || d.Source != wantSource || d.Subject != wantSubject {
				t.Errorf("step 1/2 delivery attributes = (%q, %q, %q), want (%q, %q, %q)", d.Type, d.Source, d.Subject, event.TopicPublished, wantSource, wantSubject)
			}
		}
		if len(postIDs) != 3 {
			t.Fatalf("expected 3 deliveries in step 1+2, got %d (%v)", len(postIDs), postIDs)
		}
		if postIDs[0] == "" || postIDs[0] != postIDs[1] || postIDs[1] != postIDs[2] {
			t.Fatalf("step 1 and 2 must share one non-empty event id, got %v", postIDs)
		}
		if len(dryIDs) != 1 || dryIDs[0] == "" {
			t.Fatalf("expected 1 dry-run delivery in step 3 with non-empty id, got %v", dryIDs)
		}
		step12ID, step3ID = postIDs[0], dryIDs[0]
		if step12ID == fileID || earlier[step12ID] {
			t.Errorf("step 1/2 id %q was already used (fileID=%q, earlier=%v)", step12ID, fileID, earlier)
		}
		if step3ID == fileID || step3ID == step12ID || earlier[step3ID] {
			t.Errorf("step 3 id %q was already used (step12=%q, fileID=%q, earlier=%v)", step3ID, step12ID, fileID, earlier)
		}
		return earlier, step12ID, step3ID
	}

	_, run1Step12, run1Step3 := collectStepIDs(t, m1.snapshotDeliveries())

	// A second run with the same -event file must also get fresh ids not used in run 1.
	addr2 := postsOnceFreeAddr(t)
	m2 := newPostsOnceMock(t, makeHandler(addr2))
	out2, err2 := postsOnceRunQuiet("conformance", "-outside", addr2, "-event", evPath, m2.srv.URL)
	postsOnceAssertAll7Pass(t, out2, err2)
	_, run2Step12, run2Step3 := collectStepIDs(t, m2.snapshotDeliveries())
	if run2Step12 == run1Step12 || run2Step12 == run1Step3 {
		t.Errorf("run 2 step 1/2 reused id %q from run 1 (%q, %q)", run2Step12, run1Step12, run1Step3)
	}
	if run2Step3 == run1Step12 || run2Step3 == run1Step3 {
		t.Errorf("run 2 step 3 reused id %q from run 1 (%q, %q)", run2Step3, run1Step12, run1Step3)
	}
}

func TestPostsOncePreflightErrors(t *testing.T) {
	dir := t.TempDir()
	validEv, err := conformance.Trigger()
	if err != nil {
		t.Fatal(err)
	}
	validFile := postsOnceWriteEventFile(t, dir, "valid.json", validEv)

	writeRaw := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	badJSON := writeRaw("bad.json", "{not json")
	emptyFile := writeRaw("empty.json", "")
	notEventObj := writeRaw("not-event.json", `{"hello":"world"}`)
	notEventArr := writeRaw("arr.json", `[1,2,3]`)
	badVersion := writeRaw("bad-ver.json", `{"specversion":"0.3","type":"dev.flyerbase.document.v1.created"}`)

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busyAddr := busy.Addr().String()
	t.Cleanup(func() { _ = busy.Close() })

	client := postsOnceNewClient(t)
	var activeLedger atomic.Value
	activeLedger.Store("")
	m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
		if d.DryRun {
			return false, 0
		}
		if a, _ := activeLedger.Load().(string); a != "" {
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, a, "/ok", d.ID+"-1", true, []byte(`{"ok":true}`))
		}
		return false, 0
	})

	freeAddr := postsOnceFreeAddr(t)
	cases := []struct {
		name string
		args []string
	}{
		{"address-taken", []string{"conformance", "-outside", busyAddr, m.srv.URL}},
		{"missing-event-file", []string{"conformance", "-outside", freeAddr, "-event", filepath.Join(dir, "does-not-exist.json"), m.srv.URL}},
		{"directory-as-event-file", []string{"conformance", "-outside", freeAddr, "-event", dir, m.srv.URL}},
		{"invalid-json-event", []string{"conformance", "-outside", freeAddr, "-event", badJSON, m.srv.URL}},
		{"empty-event-file", []string{"conformance", "-outside", freeAddr, "-event", emptyFile, m.srv.URL}},
		{"json-object-not-event", []string{"conformance", "-outside", freeAddr, "-event", notEventObj, m.srv.URL}},
		{"json-array-not-event", []string{"conformance", "-outside", freeAddr, "-event", notEventArr, m.srv.URL}},
		{"wrong-specversion-event", []string{"conformance", "-outside", freeAddr, "-event", badVersion, m.srv.URL}},
		{"event-without-outside", []string{"conformance", "-event", validFile, m.srv.URL}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := m.totalHits.Load()
			out, err := postsOnceRunQuiet(tc.args...)
			if err == nil {
				t.Fatalf("%s: expected error before anything is sent, got nil\noutput:\n%s", tc.name, out)
			}
			if strings.Contains(err.Error(), "flag provided but not defined") {
				t.Fatalf("%s: flags not implemented: %v", tc.name, err)
			}
			if got := m.totalHits.Load() - before; got != 0 {
				t.Errorf("%s: function received %d request(s), want 0 before error", tc.name, got)
			}
			if tc.name == "missing-event-file" {
				if ln, lerr := net.Listen("tcp", freeAddr); lerr != nil {
					t.Errorf("%s: ledger address %s left bound after error: %v", tc.name, freeAddr, lerr)
				} else {
					_ = ln.Close()
				}
			}
		})
	}

	// Positive sanity check: once the address is free and the event is valid, the command succeeds.
	if err := busy.Close(); err != nil {
		t.Fatal(err)
	}
	activeLedger.Store(busyAddr)
	out, err := postsOnceRunQuiet("conformance", "-outside", busyAddr, "-event", validFile, m.srv.URL)
	postsOnceAssertAll7Pass(t, out, err)
}

func TestPostsOnceCLIWithoutOutsideAndDocs(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "flyerbase")
	if out, err := exec.Command("go", "build", "-ldflags=-s -w", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build flyerbase: %v\n%s", err, out)
	}
	runCLI := func(args ...string) (stdout, stderr string, exitCode int) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				exitCode = ee.ExitCode()
			} else {
				exitCode = -1
			}
		}
		return outBuf.String(), errBuf.String(), exitCode
	}

	t.Run("without-outside-unchanged", func(t *testing.T) {
		// Conforming function that does not post anywhere: passes 5 checks, exits 0.
		good := newPostsOnceMock(t, nil)
		stdout, stderr, code := runCLI("functions", "conformance", good.srv.URL)
		if code != 0 {
			t.Fatalf("exit %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		order, res := postsOnceParseOutput(stdout)
		if !slices.Equal(order, postsOnceBaseOrder) {
			t.Fatalf("without -outside check order = %v, want %v\nstdout:\n%s", order, postsOnceBaseOrder, stdout)
		}
		for _, name := range postsOnceBaseOrder {
			if !res[name].OK {
				t.Errorf("check %s failed: %s", name, res[name].Detail)
			}
		}
		if !strings.Contains(stdout, "5 checks passed") {
			t.Errorf("expected \"5 checks passed\" without -outside:\n%s", stdout)
		}
		if strings.Contains(stdout, "posts-once") || strings.Contains(stdout, "dry-run-posts-nothing") {
			t.Errorf("without -outside output must not mention posts-once or dry-run-posts-nothing:\n%s", stdout)
		}

		// Failing function without -outside: exits 1, no outside checks.
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer bad.Close()
		stdout, _, code = runCLI("functions", "conformance", bad.URL)
		if code != 1 {
			t.Fatalf("failing function without -outside: exit %d, want 1\nstdout:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "FAIL  accepts: status 500") {
			t.Errorf("unexpected output:\n%s", stdout)
		}
		if strings.Contains(stdout, "posts-once") || strings.Contains(stdout, "dry-run-posts-nothing") {
			t.Errorf("without -outside failure output must not mention posts-once or dry-run-posts-nothing:\n%s", stdout)
		}
	})

	t.Run("with-outside-exit-codes", func(t *testing.T) {
		client := postsOnceNewClient(t)
		path := "/" + postsOnceRand("cli")
		body := []byte(fmt.Sprintf(`{"v":%q}`, postsOnceRand("v")))

		addrOK := postsOnceFreeAddr(t)
		good := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addrOK, path, d.ID+"-1", true, body)
			return false, 0
		})
		stdout, stderr, code := runCLI("functions", "conformance", "-outside", addrOK, good.srv.URL)
		if code != 0 {
			t.Fatalf("with -outside passing function: exit %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		postsOnceAssertAll7Pass(t, stdout, nil)

		addrBad := postsOnceFreeAddr(t)
		bad := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.DryRun {
				return false, 0
			}
			_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addrBad, path, "", false, body)
			return false, 0
		})
		stdout, _, code = runCLI("functions", "conformance", "-outside", addrBad, bad.srv.URL)
		if code != 1 {
			t.Fatalf("with -outside failing function: exit %d, want 1\nstdout:\n%s", code, stdout)
		}
		order, res := postsOnceParseOutput(stdout)
		if !slices.Equal(order, postsOnceOutsideOrder) || res["posts-once"].OK {
			t.Fatalf("expected posts-once failure in CLI output:\n%s", stdout)
		}
	})

	t.Run("help-and-functions-guide", func(t *testing.T) {
		stdout, stderr, _ := runCLI("functions", "-h")
		help := stdout + stderr
		for _, want := range []string{"conformance", "-outside", "-event"} {
			if !strings.Contains(help, want) {
				t.Errorf("flyerbase functions -h doesn't mention %q:\n%s", want, help)
			}
		}

		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "functions.md"))
		if err != nil {
			t.Fatal(err)
		}
		doc := string(raw)
		_, confSection, found := strings.Cut(doc, "\n## Conformance\n")
		if !found {
			t.Fatal("docs/functions.md has no ## Conformance section")
		}
		confSection, _, _ = strings.Cut(confSection, "\n## ")
		for _, want := range []string{"-outside", "-event", "posts-once", "dry-run-posts-nothing"} {
			if !strings.Contains(confSection, want) {
				t.Errorf("docs/functions.md under Conformance doesn't mention %q", want)
			}
		}
		if !strings.Contains(doc, "Idempotency-Key") {
			t.Fatal("docs/functions.md doesn't mention Idempotency-Key")
		}
		// Collect every top-level section mentioning Idempotency-Key and check that it
		// explains what the key should be made of: the event's id, and which posting of
		// that event it is.
		var keySections strings.Builder
		for _, sec := range strings.Split(doc, "\n## ") {
			if strings.Contains(sec, "Idempotency-Key") {
				keySections.WriteString(sec)
				keySections.WriteByte('\n')
			}
		}
		ks := keySections.String()
		hasEventID := regexp.MustCompile(`(?i)(ce-id|event(?:'s|’s)?\s+id|\bid\b.{0,25}event)`).MatchString(ks)
		hasWhichPosting := regexp.MustCompile(`(?i)(which.{0,25}(posting|write|request|call|payment|action)|(posting|write|request|call|payment|action)(?:'s|’s)?\s+(number|index|name|id|identifier|position|order|step|suffix|tag|within|of\s+(that|the)\s+event|in\s+(that|the)\s+event)|(number|index|name|identifier|step|position|order|suffix|tag|slot)\s+.{0,25}(posting|write|request|call|payment|action))`).MatchString(ks)
		if !hasEventID || !hasWhichPosting {
			t.Errorf("docs/functions.md must say what Idempotency-Key should be made of (the event's id, and which posting of that event it is); hasEventID=%t hasWhichPosting=%t", hasEventID, hasWhichPosting)
		}
	})
}

// A process-local counter may look unique when the checker runs twice in the
// same process. Run the command in two clean copies of the test executable.
func TestPostsOnceFreshProcessIDs(t *testing.T) {
	const child = "FLYERBASE_TEST_POSTS_ONCE_IDS"
	const mark = "conformance-step-ids="
	if os.Getenv(child) == "1" {
		addr := postsOnceFreeAddr(t)
		client := postsOnceNewClient(t)
		m := newPostsOnceMock(t, func(_ *http.Request, d postsOnceDelivery) (bool, int) {
			if d.AfterBadData && !d.DryRun {
				_, _, _ = postsOnceCallLedger(context.Background(), client, http.MethodPost, addr, "/ledger", d.ID+"-1", true, d.Body)
			}
			return false, 0
		})
		out, err := postsOnceRunQuiet("conformance", "-outside", addr, m.srv.URL)
		postsOnceAssertAll7Pass(t, out, err)
		var normal, dry []string
		for _, d := range m.snapshotDeliveries() {
			if !d.AfterBadData {
				continue
			}
			if d.DryRun {
				dry = append(dry, d.ID)
			} else {
				normal = append(normal, d.ID)
			}
		}
		if len(normal) != 3 || len(dry) != 1 || normal[0] != normal[1] || normal[1] != normal[2] {
			t.Fatalf("invalid deliveries: %q %q", normal, dry)
		}
		raw, err := json.Marshal([]string{normal[0], dry[0]})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(mark + string(raw))
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestPostsOnceFreshProcessIDs$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "GORACE=atexit_sleep_ms=0")
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("conformance subprocess: %v\n%s", err, out)
		}
		_, tail, ok := strings.Cut(string(out), mark)
		line, _, _ := strings.Cut(tail, "\n")
		var ids []string
		if !ok || json.Unmarshal([]byte(line), &ids) != nil || len(ids) != 2 {
			t.Fatalf("missing step IDs: %s", out)
		}
		for _, id := range ids {
			if id == "" || seen[id] {
				t.Fatalf("empty or reused event id %q", id)
			}
			seen[id] = true
		}
	}
}
