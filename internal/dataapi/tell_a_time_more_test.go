package dataapi

import (
	"fmt"
	"testing"
)

// TestTellATimeMore checks places where imported rules also read a document
// value: inside a conditional expression (c ? a : b), through a dynamic map
// key (data[key] or data.get(key, default)), in fields whose names require
// quoting in ADR-0016 type paths, and in int()/split() on a get() document.
func TestTellATimeMore(t *testing.T) {
	t.Run("ternary", func(t *testing.T) {
		t.Parallel()
		h, docs, _ := tellWorld(t)
		type check struct {
			action, cond string
			want         map[string]bool
		}
		for _, tc := range []check{
			{"get", "(request.auth != null ? resource.data.a : 'q') == '" + tellTime + "'", map[string]bool{"time": false, "textC": true}},
			{"get", "(request.auth != null ? resource.data.a : 'q') == '" + tellBytes + "'", map[string]bool{"bytes": false, "text64": true}},
			{"get", "(request.auth != null ? resource.data.a : 'q') == '" + tellRef + "'", map[string]bool{"ref": false, "textP": true}},
			{"get", "(request.auth != null ? resource.data.a : 'q') != '" + tellTime + "'", map[string]bool{"time": true, "textC": false}},
			{"get", "(request.auth != null ? resource.data.a : 'q') == resource.data.b", map[string]bool{
				"time=textC": false, "bytes=text64": false, "ref=textP": false,
				"time=time": true, "bytes=bytes": true, "ref=ref": true, "textC=textC": true,
			}},
			{"get", "(request.auth != null ? resource.data.m.k : 'q') == '" + tellTime + "'", map[string]bool{"time": false, "textC": true}},
			{"create", "(request.auth != null ? request.resource.data.a : 'q') == '" + tellTime + "'", map[string]bool{"time": false, "textC": true}},
		} {
			if !tellUse(t, h, tc.action, tc.cond) {
				t.Errorf("%s: the import reports it:\n%s", tc.cond, h.res.Report.Markdown())
				continue
			}
			for name, want := range tc.want {
				if got := tellAsk(t, h, tc.action, name, docs[name]); got != want {
					t.Errorf("%s: %s of %s gives %t, Firestore %t", tc.cond, tc.action, name, got, want)
				}
			}
		}
	})

	t.Run("dynamic key", func(t *testing.T) {
		t.Parallel()
		h, docs, _ := tellWorld(t)
		type check struct {
			action, uid, cond string
			want              map[string]bool
		}
		for _, tc := range []check{
			{"get", "a", "resource.data[request.auth.uid] is string", map[string]bool{
				"time": false, "bytes": false, "ref": false, "textC": true, "text64": true, "textP": true, "word": true,
			}},
			{"get", "a", "!(resource.data[request.auth.uid] is string)", map[string]bool{
				"time": true, "bytes": true, "ref": true, "textC": false, "text64": false, "textP": false, "word": false,
			}},
			{"get", "a", "resource.data[request.auth.uid] == '" + tellTime + "'", map[string]bool{"time": false, "textC": true}},
			{"get", "a", "resource.data[request.auth.uid] != '" + tellTime + "'", map[string]bool{"time": true, "textC": false}},
			{"get", "a", "resource.data[request.auth.uid] in ['" + tellTime + "', 'q']", map[string]bool{"time": false, "textC": true}},
			{"get", "a", "resource.data[request.auth.uid] == resource.data.b", map[string]bool{
				"time=textC": false, "bytes=text64": false, "ref=textP": false,
				"time=time": true, "bytes=bytes": true, "ref=ref": true, "textC=textC": true,
			}},
			{"get", "a", "resource.data[request.auth.uid] in resource.data.o", map[string]bool{
				"time=textC": false, "bytes=text64": false, "ref=textP": false,
				"time=time": true, "bytes=bytes": true, "ref=ref": true, "textC=textC": true,
			}},
			{"get", "k", "resource.data.m[request.auth.uid] is string", map[string]bool{
				"time": false, "bytes": false, "ref": false, "textC": true,
			}},
			{"get", "a", "resource.data.get(request.auth.uid, 'q') is string", map[string]bool{
				"time": false, "bytes": false, "ref": false, "textC": true,
			}},
			{"get", "a", "resource.data.get(request.auth.uid, 'q') == '" + tellTime + "'", map[string]bool{"time": false, "textC": true}},
			{"create", "a", "request.resource.data[request.auth.uid] is string", map[string]bool{
				"time": false, "bytes": false, "ref": false, "textC": true,
			}},
			{"get", "a", "get(/databases/$(database)/documents/kept/$(id)).data[request.auth.uid] is string", map[string]bool{
				"time": false, "bytes": false, "ref": false, "textC": true,
			}},
		} {
			if !tellUse(t, h, tc.action, tc.cond) {
				t.Errorf("%s: the import reports it:\n%s", tc.cond, h.res.Report.Markdown())
				continue
			}
			hdr := fractionsClaimsHeader(tc.uid, "")
			for name, want := range tc.want {
				if got := tellAskAs(t, h, hdr, tc.action, name, docs[name]); got != want {
					t.Errorf("%s: %s of %s (uid=%q) gives %t, Firestore %t", tc.cond, tc.action, name, tc.uid, got, want)
				}
			}
		}

		// A timestamp from get() cannot be used as a map key.
		mapDoc := fmt.Sprintf(`{"m":{%q:1}}`, tellTime)
		h.seed("docs/key-time", mapDoc, nil)
		h.seed("docs/key-text", mapDoc, nil)
		h.seed("kept/key-time", fmt.Sprintf(`{"a":%q}`, tellTime), map[string]string{"a": "timestamp"})
		h.seed("kept/key-text", fmt.Sprintf(`{"a":%q}`, tellTime), nil)
		cond := "resource.data.m[get(/databases/$(database)/documents/kept/$(id)).data.a] == 1"
		if !tellUse(t, h, "get", cond) {
			t.Errorf("%s: the import reports it:\n%s", cond, h.res.Report.Markdown())
			return
		}
		if tellAsk(t, h, "get", "key-time", tellDoc{}) {
			t.Errorf("%s: timestamp key gives true, Firestore false", cond)
		}
		if !tellAsk(t, h, "get", "key-text", tellDoc{}) {
			t.Errorf("%s: text key gives false, Firestore true", cond)
		}
	})

	t.Run("quoted field", func(t *testing.T) {
		t.Parallel()
		h, _, _ := tellWorld(t)
		dotDoc := func(val, kind string) tellDoc {
			data := fmt.Sprintf(`{"a.b":%q,"m":{"a.b":%q},"l.a":[%q]}`, val, val, val)
			if kind == "" {
				return tellDoc{data, nil}
			}
			return tellDoc{data, map[string]string{"`a.b`": kind, "m.`a.b`": kind, "`l.a`.0": kind}}
		}
		dotDocs := map[string]tellDoc{
			"dot-time":   dotDoc(tellTime, "timestamp"),
			"dot-text":   dotDoc(tellTime, ""),
			"dot-bytes":  dotDoc(tellBytes, "bytes"),
			"dot-text64": dotDoc(tellBytes, ""),
			"dot-ref":    dotDoc(tellRef, "reference"),
			"dot-textP":  dotDoc(tellRef, ""),
		}
		for name, d := range dotDocs {
			h.seed("docs/"+name, d.data, d.types)
			h.seed("kept/"+name, d.data, d.types)
		}
		type check struct {
			action, claims, cond string
			want                 map[string]bool
		}
		for _, tc := range []check{
			{"get", "", "get(/databases/$(database)/documents/kept/$(id)).data['a.b'] == '" + tellTime + "'", map[string]bool{"dot-time": false, "dot-text": true}},
			{"get", "", "get(/databases/$(database)/documents/kept/$(id)).data.m['a.b'] == '" + tellTime + "'", map[string]bool{"dot-time": false, "dot-text": true}},
			{"get", "", "get(/databases/$(database)/documents/kept/$(id)).data['a.b'] == '" + tellBytes + "'", map[string]bool{"dot-bytes": false, "dot-text64": true}},
			{"get", "", "get(/databases/$(database)/documents/kept/$(id)).data['a.b'] == '" + tellRef + "'", map[string]bool{"dot-ref": false, "dot-textP": true}},
			{"create", "", "getAfter(/databases/$(database)/documents/made/$(id)).data['a.b'] == '" + tellTime + "'", map[string]bool{"dot-time": false, "dot-text": true}},
			{"get", fmt.Sprintf(`{"roles":[%q]}`, tellTime), "resource.data['a.b'] in request.auth.token.roles", map[string]bool{"dot-time": false, "dot-text": true}},
			{"get", fmt.Sprintf(`{"t":%q}`, tellTime), "request.auth.token.t in resource.data['l.a']", map[string]bool{"dot-time": false, "dot-text": true}},
		} {
			if !tellUse(t, h, tc.action, tc.cond) {
				t.Errorf("%s: the import reports it:\n%s", tc.cond, h.res.Report.Markdown())
				continue
			}
			hdr := fractionsClaimsHeader("alice", tc.claims)
			for name, want := range tc.want {
				if got := tellAskAs(t, h, hdr, tc.action, name, dotDocs[name]); got != want {
					t.Errorf("%s: %s of %s gives %t, Firestore %t", tc.cond, tc.action, name, got, want)
				}
			}
		}
	})

	t.Run("int of get", func(t *testing.T) {
		t.Parallel()
		h, docs, _ := tellWorld(t)
		h.seed("docs/b101", `{"a":"0101"}`, map[string]string{"a": "bytes"})
		h.seed("kept/b101", `{"a":"0101"}`, map[string]string{"a": "bytes"})
		h.seed("docs/t101", `{"a":"0101"}`, nil)
		h.seed("kept/t101", `{"a":"0101"}`, nil)
		for _, tc := range []struct {
			cond, deny, allow string
		}{
			{"int(get(/databases/$(database)/documents/kept/$(id)).data.a.split('-')[0]) == 2026", "time", "textC"},
			{"int(get(/databases/$(database)/documents/kept/$(id)).data.a) == 101", "b101", "t101"},
		} {
			translated := tellUse(t, h, "get", tc.cond)
			if tellAsk(t, h, "get", tc.deny, docs[tc.deny]) {
				t.Errorf("%s: %s gives true, Firestore false", tc.cond, tc.deny)
			}
			if translated && !tellAsk(t, h, "get", tc.allow, docs[tc.allow]) {
				t.Errorf("%s: %s gives false, Firestore true", tc.cond, tc.allow)
			}
		}
	})
}
