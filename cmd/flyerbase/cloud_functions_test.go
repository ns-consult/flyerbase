package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, text, file)
	}
}

func TestFunctionPackages(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"index.js": `import { onCall } from "firebase-functions/v2/https"; import Pay from "pay"; import { z } from "@acme/check/sub"; import "./lib/a.js"; import fs from "node:fs"; export const a = onCall(() => z);`,
		"lib/a.js": `import "../data.json";`, "data.json": "{}",
		"node_modules/pay/package.json":                  `{"name": "pay", "main": "lib/main"}`,
		"node_modules/pay/lib/main.js":                   `module.exports = require("dep");`,
		"node_modules/pay/README.md":                     "no code",
		"node_modules/pay/node_modules/dep/index.js":     `module.exports = 1;`,
		"node_modules/pay/node_modules/dep/package.json": `{"name": "dep"}`,
		"node_modules/@acme/check/package.json":          `{"name": "@acme/check", "type": "module", "exports": {"./sub": {"import": "./esm.js", "require": "./cjs.cjs"}}}`,
		"node_modules/@acme/check/esm.js":                `export const z = 1;`,
		"node_modules/@acme/check/cjs.cjs":               `exports.z = 1;`,
		"node_modules/unused/index.js":                   `1`,
	})
	b, err := packages(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, []string{"@acme/check/esm.js", "@acme/check/package.json", "pay/lib/main.js",
		"pay/node_modules/dep/index.js", "pay/node_modules/dep/package.json", "pay/package.json"}) {
		t.Errorf("packages: %q", names)
	}
	if again, _ := packages(dir); string(again) != string(b) {
		t.Error("the same packages give another file, which would clash with others' each time")
	}

	for name, tt := range map[string]struct{ code, want string }{
		"not installed": {`require("nowhere")`, "npm install"},
		"a mistake":     {`const = 1`, "index.js:1: "},
		"outside":       {`require("../outside.js")`, "isn't in functions/"},
		"native":        {`require("./fast.node")`, "isn't JavaScript"},
	} {
		dir := filepath.Join(t.TempDir(), "functions")
		writeTree(t, dir, map[string]string{"index.js": tt.code, "../outside.js": "1", "fast.node": "\x7fELF"})
		if _, err := packages(dir); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	plain := t.TempDir()
	writeTree(t, plain, map[string]string{"package.json": `{"main": "src/main.ts"}`, "src/main.ts": `const a: number = 1; export default a`})
	if b, err := packages(plain); b != nil || err != nil {
		t.Errorf("no packages: %q, %v", b, err)
	}
	if _, err := packages(t.TempDir()); err == nil || !strings.Contains(err.Error(), "no index.js") {
		t.Error(err)
	}
}

func TestDeployFunctionsToTheHostedFlyerbase(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".flyerbase/key": "k1", "app/index.html": "x", "rules/types.json": "{}",
		"functions/index.js": `require("pay")`, "functions/.env": "PRICE=5", "functions/.env.beta": "PRICE=0", "functions/.env.local": "MINE=1", "functions/.git/x": "x",
		"functions/node_modules/pay/index.js": "1",
	})
	sent := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clear(sent)
		in, err := r.MultipartReader()
		for err == nil {
			p, perr := in.NextPart()
			if err = perr; err == nil {
				b, _ := io.ReadAll(p)
				sent[p.FormName()] = string(b)
			}
		}
		_ = json.NewEncoder(w).Encode(cloudAnswer{Base: "v1", Changed: map[string][]byte{"functions/.env": []byte("PRICE=6")}})
	}))
	defer srv.Close()
	t.Setenv("FLYERBASE_KEY", "")
	deploy := func(pull bool) error {
		clear(sent)
		return toCloud(t.Context(), dir, srv.URL, pull, "", "", io.Discard)
	}
	if err := deploy(false); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(sent)); !slices.Equal(got, []string{"app/index.html", "base", "faults", "functions/.env", "functions/.env.beta", "functions/index.js",
		"functions/npm-packages.json", "parts", "rules/types.json"}) || sent["parts"] != "app rules functions" || !strings.Contains(sent["functions/npm-packages.json"], "pay/index.js") {
		t.Errorf("sent %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "functions/.env")); string(b) != "PRICE=6" {
		t.Errorf("others' variables didn't come: %q", b)
	}
	file := func(name, text string) { writeTree(t, dir, map[string]string{name: text}) }

	// Nothing goes out with a key in it, nor what is too large.
	for name, tt := range map[string]struct{ file, text, want string }{
		"a key":    {"functions/.env.beta", `STRIPE="sk_live_hunter2"`, "STRIPE looks like a key"},
		"reserved": {"functions/.env.beta", "PORT=1", "set by the platform"},
		"large":    {"functions/index.js", "//" + strings.Repeat("x", maxUnpacked), "too large"},
	} {
		file(tt.file, tt.text)
		if err := deploy(false); err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "hunter2") || len(sent) > 0 {
			t.Errorf("%s: %v, sent %d", name, err, len(sent))
		}
		file("functions/.env.beta", "")
	}
	// A pull works before npm install, and packages that nothing uses any more go.
	file("functions/index.js", `require("not-installed")`)
	if err := deploy(true); err != nil || sent["functions/index.js"] == "" {
		t.Error(err)
	}
	file("functions/index.js", "")
	file("functions/npm-packages.json", "{}")
	if err := deploy(false); err != nil || sent["functions/npm-packages.json"] != "" {
		t.Errorf("%v, %q", err, sent["functions/npm-packages.json"])
	}
}
