package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const root = "../.."

// The list says what is pinned, and the page says what is in the list.
func TestListIsTrue(t *testing.T) {
	cs, err := load(root)
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]bool{}
	for _, c := range cs {
		missing, err := c.unpinned(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range missing {
			t.Errorf("%s: %s", c.Name, m)
		}
		if len(c.Pins) == 0 || c.Source == "" || c.Range == "" && c.Lifecycle != "kubernetes" {
			t.Errorf("%s lacks a pin, a source or a range", c.Name)
		}
		for _, i := range append(c.Images, c.Manifest) {
			if i != "" && !strings.Contains(i, "@sha256:") && !strings.Contains(i, c.Version) && !strings.Contains(i, "reloader") && !strings.Contains(i, "envoy:distroless") {
				t.Errorf("%s %s: %s is of another version", c.Name, c.Version, i)
			}
		}
		for _, p := range c.Pins {
			pinned[p.Env] = true
		}
	}
	// Tools, what only the development cluster has, and what hack/raise.sh starts from aren't part of an install.
	for _, v := range []string{"KIND_VERSION", "HELM_VERSION", "REGISTRY_IMAGE", "KNATIVE_EVENTING_VERSION",
		"NATS_CHART_VERSION_BEFORE", "POSTGRES_IMAGE_BEFORE"} {
		pinned[v] = true
	}
	env, err := os.ReadFile(filepath.Join(root, envFile))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(env)) {
		if v, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") && !pinned[v] {
			t.Errorf("%s of %s isn't in %s", v, envFile, listFile)
		}
	}

	page, err := os.ReadFile(filepath.Join(root, tableFile))
	if err != nil {
		t.Fatal(err)
	}
	if want, err := withTable(string(page), cs); err != nil || want != string(page) {
		t.Errorf("%s isn't up to date (%v): go run ./hack/components table", tableFile, err)
	}
	from, to := cluster(cs)
	k := cs[slices.IndexFunc(cs, func(c component) bool { return c.Lifecycle == "kubernetes" })].Version
	if minor(from) > minor(to) || minor(k) < minor(from) || minor(k) > minor(to) {
		t.Errorf("the components share Kubernetes %s to %s, and the tests run on %s", from, to, k)
	}
}

func TestUnpinned(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "deploy/dev"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, envFile), []byte("A_VERSION=1.2.30\nB=kind:v1@sha256:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		env, text string
		there     bool
	}{{"A_VERSION", "1.2.30", true}, {"A_VERSION", "1.2.3", false}, {"VERSION", "1.2.30", false}, {"B", "kind:v1@", true}} {
		c := component{Pins: []struct{ Env, File, Text string }{{Env: tc.env, Text: tc.text}}}
		if missing, err := c.unpinned(dir); err != nil || (len(missing) == 0) != tc.there {
			t.Errorf("%s=%s: %v, %v", tc.env, tc.text, missing, err)
		}
	}
}

func TestSupport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"cycle":"1.10","eol":false,"latest":"1.10.2"},{"cycle":"1.9","eol":"2027-03-01","latest":"1.9.4"},{"cycle":"1.1","eol":true,"latest":"1.1.9"}]`))
	}))
	defer srv.Close()
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct {
		c    component
		now  string
		want string
	}{
		{component{Lifecycle: "x", Version: "1.10.2"}, "2027-01-01", ""},
		{component{Lifecycle: "x", Version: "1.10.1"}, "2027-01-01", "is behind the patch release 1.10.2"},
		{component{Lifecycle: "x", Version: "1.9.4"}, "2027-01-01", ""},
		{component{Lifecycle: "x", Version: "1.9.4"}, "2027-02-01", "is supported only until 2027-03-01"},
		{component{Lifecycle: "x", Version: "1.9.4"}, "2027-03-01", "is no longer supported since 2027-03-01"},
		{component{Lifecycle: "x", Version: "1.1.9"}, "2027-01-01", "is no longer supported"},
		{component{Until: "2027-03-01"}, "2027-01-01", ""},
		{component{Until: "2027-03-01"}, "2027-04-01", "is no longer supported since 2027-03-01"},
		{component{}, "2027-04-01", ""},
	} {
		got, err := tc.c.support(t.Context(), srv.URL+"/", day(tc.now))
		if err != nil || strings.Join(got, "; ") != tc.want {
			t.Errorf("%+v on %s: %q, %v, want %q", tc.c, tc.now, got, err, tc.want)
		}
	}
	// A version that the page doesn't know isn't taken for a good one.
	if _, err := (component{Lifecycle: "x", Version: "2.0.0"}).support(t.Context(), srv.URL+"/", day("2027-01-01")); err == nil {
		t.Error("an unknown release")
	}
}

func TestImagesOfAManifest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("  - image: a.io/b@sha256:1\n    image: \"c:2\"\n    image: c:2\n    image: \"disabled\"\n    image:\n      type: string\n"))
	}))
	defer srv.Close()
	got, err := component{Manifest: srv.URL}.images(t.Context())
	if err != nil || !slices.Equal(got, []string{"a.io/b@sha256:1", "c:2"}) {
		t.Errorf("%q, %v", got, err)
	}
}
