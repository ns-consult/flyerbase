package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// slashSites serves a folder in both ways: on this computer, and by the hosting server after a
// deploy.
func slashSites(t *testing.T, dir, config string) map[string]string {
	t.Helper()
	file := serveSiteConfig(t, config)
	return map[string]string{"hosting serve": serveSite(t, dir, "-config", file), "the hosting server": serveSiteAsHosted(t, dir, file)}
}

// slashTo is where an answer sends a browser that asked for path: the address below the site, or
// a whole one if that is another site. It is nothing for an answer that sends nobody anywhere.
func slashTo(t *testing.T, at, path string, got serveSiteAnswer) string {
	t.Helper()
	to := got.header.Get("Location")
	if got.status/100 != 3 || got.status == http.StatusNotModified {
		if to != "" {
			t.Errorf("GET %s: %d with the Location %q", path, got.status, to)
		}
		return ""
	}
	if strings.ContainsAny(to, " \"#<>^`{|}") {
		t.Errorf("GET %s: %d to %q, which isn't written as an address is", path, got.status, to)
	}
	// A browser takes \ for /, so what begins with /\ is another site for it, as // is.
	from, err := url.Parse(at + path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := from.Parse(strings.ReplaceAll(to, `\`, "/"))
	if err != nil || to == "" {
		t.Errorf("GET %s: %d to %q, which is no address: %v", path, got.status, to, err)
		return "?"
	}
	return strings.TrimPrefix(u.String(), at)
}

// slashSame says if two addresses are the same, however they are escaped.
func slashSame(a, b string) bool {
	x, err := url.Parse(a)
	y, err2 := url.Parse(b)
	return err == nil && err2 == nil && x.Scheme == y.Scheme && x.Host == y.Host && x.Path == y.Path && x.RawQuery == y.RawQuery
}

// slashCase is an address, and what it answers with each setting: the file whose text it is, or
// after -> where it sends a visitor, or a status.
type slashCase struct{ path, off, on string }

func slashCheck(t *testing.T, name, at string, text map[string]string, path, want string) {
	t.Helper()
	// A query changes nothing, and goes along.
	for _, query := range []string{"", "?a=b&c=%2F+1&a=" + serveSiteWord("") + "&to=/x/?y/"} {
		got := serveSiteAsk(t, http.MethodGet, at, path+query)
		to := slashTo(t, at, path+query, got)
		if where, sent := strings.CutPrefix(want, "->"); sent {
			if got.status != http.StatusMovedPermanently || !slashSame(to, where+query) {
				t.Errorf("%s: GET %s: %d to %q, want 301 to %s", name, path+query, got.status, to, where+query)
			}
		} else if file, there := text[want]; there && (got.status != http.StatusOK || got.body != file) {
			t.Errorf("%s: GET %s: %d %q to %q, want the text of %s", name, path+query, got.status, got.body, to, want)
		} else if !there && (fmt.Sprint(got.status) != want || want == "404" && got.body != text["404.html"]) {
			t.Errorf("%s: GET %s: %d %q to %q, want %s", name, path+query, got.status, got.body, to, want)
		}
		head := serveSiteAsk(t, http.MethodHead, at, path+query)
		if head.status != got.status || head.header.Get("Location") != got.header.Get("Location") {
			t.Errorf("%s: HEAD %s: %d to %q, and GET %d to %q", name, path+query, head.status, head.header.Get("Location"), got.status, got.header.Get("Location"))
		}
	}
}

// slashArrives follows an address as a browser does. It has to come to an end soon, on this site.
func slashArrives(t *testing.T, name, at, path string) (end string, got serveSiteAnswer) {
	t.Helper()
	end = path
	for range 4 {
		got = serveSiteAsk(t, http.MethodGet, at, end)
		to := slashTo(t, at, end, got)
		if to == "" {
			return end, got
		}
		if !strings.HasPrefix(to, "/") {
			t.Errorf("%s: %s leads to another site, %s", name, path, to)
			return end, got
		}
		end = to
	}
	t.Errorf("%s: a visitor of %s is sent on and on, now to %s", name, path, end)
	return end, got
}

// slashFiles makes up a site: each file's text says which one it is.
func slashFiles(names ...string) map[string]string {
	text := map[string]string{}
	for _, name := range append(names, "index.html", "404.html") {
		text[name] = "This is " + name + ": " + serveSiteWord("") + "\n"
	}
	return text
}

func slashAddress(name string) string { return "/" + (&url.URL{Path: name}).EscapedPath() }

// With false a page is at the address without the slash, with true at the one with it, whether it
// is a file of its name or the index of a folder.
func TestSlashesOfPages(t *testing.T) {
	word := func() string { return serveSiteWord("") }
	page, docs, guide, both, dotted, bare, photos := word(), word(), word(), word(), serveSiteWord("v1."), serveSiteWord("LICENSE-"), word()
	odd, asks, half, host, back, late, fn := "a "+word()+" é+&", serveSiteWord("what?"), serveSiteWord("50%25"), serveSiteWord("evil.")+".example", serveSiteWord(`\evil.`)+".example", word(), serveSiteWord("fn-")
	sharp, marks, twin := serveSiteWord("c#"), serveSiteWord("a\"<b>^{c}|`;=+[d]"), word()
	logo := word() + ".png"
	text := slashFiles(page+".html", docs+"/index.html", docs+"/"+guide+".html", docs+"/"+photos+"/"+guide+"/index.html", both+".html", both+"/index.html", both+"/"+guide+".html", dotted+".html", dotted+"/"+guide+".png",
		bare, logo, photos+"/"+logo, odd+".html", asks+"/index.html", half+".html", host+".html", host+"/"+host+"/index.html", back+"/index.html", "spa/"+page+".html", "app/"+guide+".html",
		"drafts/"+page+".html", "drafts/"+docs+"/index.html", ".hidden/"+page+".html", "moved/"+late+".html", "fn/"+page+".html",
		sharp+".html", "in "+sharp+"/index.html", marks+".html", marks+"/"+marks+"/index.html", twin, twin+".html")
	dir := serveSiteDir(t, text)
	routes := fmt.Sprintf(`"ignore": ["drafts/**"],
	"redirects": [{"source": "/old/:rest*", "destination": "/%[1]s/:rest"}, {"source": "/moved/*", "destination": "/%[2]s", "type": 302}, {"source": "/away/:x", "destination": "https://example.com/:x/?from=u"}],
	"rewrites": [{"source": "/app/**", "destination": "/spa/%[2]s.html"}, {"source": "/fn/**", "function": "%[3]s"}, {"source": "/lost/**", "destination": "/not-there.html"}],
	"headers": [{"source": "/%[2]s", "headers": [{"key": "X-Page", "value": "%[1]s"}]}, {"regex": "/%[2]s", "headers": [{"key": "X-Bare", "value": "%[1]s"}]}]`, docs, page, fn)
	cases := []slashCase{
		{"/", "index.html", "index.html"},
		{"/" + page, page + ".html", "->/" + page + "/"},
		{"/" + page + "/", "->/" + page, page + ".html"},
		{"/" + docs, docs + "/index.html", "->/" + docs + "/"},
		{"/" + docs + "/", "->/" + docs, docs + "/index.html"},
		{"/" + docs + "/" + guide, docs + "/" + guide + ".html", "->/" + docs + "/" + guide + "/"},
		{"/" + docs + "/" + guide + "/", "->/" + docs + "/" + guide, docs + "/" + guide + ".html"},
		{"/" + docs + "/" + photos + "/" + guide, docs + "/" + photos + "/" + guide + "/index.html", "->/" + docs + "/" + photos + "/" + guide + "/"},
		{"/" + docs + "/" + photos + "/" + guide + "/", "->/" + docs + "/" + photos + "/" + guide, docs + "/" + photos + "/" + guide + "/index.html"},
		// Where both are there, each address shows what it does without the setting.
		{"/" + both, both + ".html", "->/" + both + "/"},
		{"/" + both + "/", "->/" + both, both + "/index.html"},
		// A dot in a name doesn't make it a file.
		{"/" + dotted, dotted + ".html", "->/" + dotted + "/"},
		{"/" + dotted + "/", "->/" + dotted, dotted + ".html"},
		// Files are where they are, also those of pages.
		{"/" + logo, logo, logo},
		{"/" + logo + "/", "404", "404"},
		{"/" + bare, bare, bare},
		{"/" + bare + "/", "404", "404"},
		{"/" + photos + "/" + logo, photos + "/" + logo, photos + "/" + logo},
		{"/" + photos + "/" + logo + "/", "404", "404"},
		{"/index.html", "index.html", "index.html"},
		{"/" + page + ".html", page + ".html", page + ".html"},
		{"/" + page + ".html/", "404", "404"},
		{"/" + docs + "/index.html", docs + "/index.html", docs + "/index.html"},
		// No page is here, or none that a deploy takes.
		{"/" + late, "404", "404"},
		{"/" + late + "/", "404", "404"},
		{"/" + photos, "404", "404"},
		{"/" + photos + "/", "404", "404"},
		{"/" + page + "/" + guide, "404", "404"},
		{"/" + page + "/" + guide + "/", "404", "404"},
		{"/drafts/" + page, "404", "404"},
		{"/drafts/" + page + "/", "404", "404"},
		{"/drafts/" + docs, "404", "404"},
		{"/drafts/" + docs + "/", "404", "404"},
		{"/.hidden/" + page + "/", "404", "404"},
		{"/" + strings.ToUpper(page) + "/", "404", "404"},
		{"/" + strings.ToUpper(page), "404", "404"},
		{"/lost/" + late, "404", "404"},
		{"/lost/" + late + "/", "404", "404"},
		// A rewrite answers as it does without the setting, but a page goes before it.
		{"/app/" + late, "spa/" + page + ".html", "spa/" + page + ".html"},
		{"/app/" + late + "/", "spa/" + page + ".html", "spa/" + page + ".html"},
		{"/app/" + late + "/" + docs + "/", "spa/" + page + ".html", "spa/" + page + ".html"},
		{"/app", "spa/" + page + ".html", "spa/" + page + ".html"},
		{"/app/", "spa/" + page + ".html", "spa/" + page + ".html"},
		{"/app/" + guide, "app/" + guide + ".html", "->/app/" + guide + "/"},
		{"/app/" + guide + "/", "->/app/" + guide, "app/" + guide + ".html"},
		{"/fn/" + late, "502", "502"},
		{"/fn/" + late + "/", "502", "502"},
		{"/fn/" + page, "fn/" + page + ".html", "->/fn/" + page + "/"},
		{"/fn/" + page + "/", "->/fn/" + page, "fn/" + page + ".html"},
		// Names can have anything in them, and an address is written as addresses are.
		{slashAddress(odd), odd + ".html", "->" + slashAddress(odd) + "/"},
		{slashAddress(odd) + "/", "->" + slashAddress(odd), odd + ".html"},
		{slashAddress(asks), asks + "/index.html", "->" + slashAddress(asks) + "/"},
		{slashAddress(asks) + "/", "->" + slashAddress(asks), asks + "/index.html"},
		{slashAddress(half), half + ".html", "->" + slashAddress(half) + "/"},
		{slashAddress(half) + "/", "->" + slashAddress(half), half + ".html"},
		{slashAddress(back), back + "/index.html", "->" + slashAddress(back) + "/"},
		{slashAddress(back) + "/", "->" + slashAddress(back), back + "/index.html"},
		{slashAddress(sharp), sharp + ".html", "->" + slashAddress(sharp) + "/"},
		{slashAddress(sharp) + "/", "->" + slashAddress(sharp), sharp + ".html"},
		{slashAddress("in " + sharp), "in " + sharp + "/index.html", "->" + slashAddress("in "+sharp) + "/"},
		{slashAddress("in "+sharp) + "/", "->" + slashAddress("in "+sharp), "in " + sharp + "/index.html"},
		{slashAddress(marks), marks + ".html", "->" + slashAddress(marks) + "/"},
		{slashAddress(marks) + "/", "->" + slashAddress(marks), marks + ".html"},
		{slashAddress(marks + "/" + marks), marks + "/" + marks + "/index.html", "->" + slashAddress(marks+"/"+marks) + "/"},
		{slashAddress(marks+"/"+marks) + "/", "->" + slashAddress(marks+"/"+marks), marks + "/" + marks + "/index.html"},
		// A file is at its own name, also beside a page that is called the same.
		{"/" + twin, twin, twin},
		{"/" + twin + ".html", twin + ".html", twin + ".html"},
		// //evil.example/ is an address of this site, and what begins like it is another site's.
		{"//" + host + "/", "->/" + host, host + ".html"},
		{"/%2F" + host + "/", "->/" + host, host + ".html"},
		{"//" + host, host + ".html", "->/" + host + "/"},
		{"//" + host + "/" + host, host + "/" + host + "/index.html", "->/" + host + "/" + host + "/"},
		{"//" + host + "/" + host + "/", "->/" + host + "/" + host, host + "/" + host + "/index.html"},
	}
	for form, raw := range map[string]string{"firebase.json": `{"hosting": {"public": "dist", "trailingSlash": %v, "cleanUrls": true, ` + routes + `}}`, "config": `{` + strings.TrimPrefix(routes, `"ignore": ["drafts/**"],`) + `, "trailingSlash": %v}`} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s %v", form, on), func(t *testing.T) {
				for name, at := range slashSites(t, dir, fmt.Sprintf(raw, on)) {
					for _, c := range cases {
						if form == "config" && strings.HasPrefix(c.path, "/drafts/") {
							continue // only a firebase.json says what to leave out
						}
						want := map[bool]string{false: c.off, true: c.on}[on]
						slashCheck(t, name, at, text, c.path, want)
						if strings.HasPrefix(want, "->") {
							if end, got := slashArrives(t, name, at, c.path); got.status != http.StatusOK || !strings.HasPrefix(got.body, "This is ") || end != "/" && strings.HasSuffix(end, "/") != on {
								t.Errorf("%s: %s leads to %s, with %d %q, want its page", name, c.path, end, got.status, got.body)
							}
						}
					}
					// However many slashes there are, there is an end, and the page is there.
					for _, path := range []string{"/" + page + "//", "//" + page + "//", "/" + docs + "//" + guide, "/" + docs + "//" + guide + "//", "/%2F%2F" + host + "//", "///", "/" + docs + "/%2F", "/" + docs + "/%2F?x=//evil.example/"} {
						if _, got := slashArrives(t, name, at, path); got.status != http.StatusOK || !strings.HasPrefix(got.body, "This is ") {
							t.Errorf("%s: %s leads to %d %q, want its page", name, path, got.status, got.body)
						}
					}

					// The site's own redirects come first, also for a page that is there.
					for _, slash := range []string{"", "/"} {
						for path, want := range map[string]string{"/old/" + guide: "/" + docs + "/" + guide, "/moved/" + late: "/" + page, "/away/" + late: "https://example.com/" + late + "/?from=u"} {
							status := map[bool]int{true: http.StatusFound, false: http.StatusMovedPermanently}[strings.HasPrefix(path, "/moved")]
							if got := serveSiteAsk(t, http.MethodGet, at, path+slash); got.status != status || got.header.Get("Location") != want {
								t.Errorf("%s: GET %s: %d to %q, want %d to %s, which the config says", name, path+slash, got.status, got.header.Get("Location"), status, want)
							}
						}
					}

					// The page is as it was: its headers, its type, its ETag, and who may ask for it.
					there := map[bool]string{false: "/" + page, true: "/" + page + "/"}[on]
					got := serveSiteAsk(t, http.MethodGet, at, there)
					if h := got.header; h.Get("X-Page") != docs || h.Get("X-Bare") != docs || h.Get("Cache-Control") != "no-cache" || !strings.HasPrefix(h.Get("Content-Type"), "text/html") || h.Get("ETag") == "" {
						t.Errorf("%s: GET %s has the headers %v", name, there, h)
					}
					if again := serveSiteAsk(t, http.MethodGet, at, there, "If-None-Match", got.header.Get("ETag")); again.status != http.StatusNotModified {
						t.Errorf("%s: GET %s with its ETag: %d, want 304", name, there, again.status)
					}
					for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
						for _, path := range []string{"/" + page, "/" + page + "/", "/" + docs, "/" + docs + "/"} {
							if got := serveSiteAsk(t, method, at, path); got.status != http.StatusMethodNotAllowed {
								t.Errorf("%s: %s %s: %d to %q, want 405, as without the setting", name, method, path, got.status, got.header.Get("Location"))
							}
						}
						for _, path := range []string{"/fn/" + late, "/fn/" + late + "/"} {
							if got := serveSiteAsk(t, method, at, path); got.status != http.StatusBadGateway {
								t.Errorf("%s: %s %s: %d to %q, want the function", name, method, path, got.status, got.header.Get("Location"))
							}
						}
					}
				}
			})
		}
	}
}

// In a site of one page, which a rewrite gives for every other address, the pages that are there
// have their slashes too.
func TestSlashesBesideARewriteOfEverything(t *testing.T) {
	page, docs, other := serveSiteWord(""), serveSiteWord(""), serveSiteWord("")
	text := slashFiles(page+".html", docs+"/index.html", "logo.png")
	dir := serveSiteDir(t, text)
	for _, on := range []bool{false, true} {
		for name, at := range slashSites(t, dir, fmt.Sprintf(`{"hosting": {"trailingSlash": %v, "rewrites": [{"source": "**", "destination": "/index.html"}]}}`, on)) {
			for _, c := range []slashCase{
				{"/", "index.html", "index.html"},
				{"/" + page, page + ".html", "->/" + page + "/"},
				{"/" + page + "/", "->/" + page, page + ".html"},
				{"/" + docs, docs + "/index.html", "->/" + docs + "/"},
				{"/" + docs + "/", "->/" + docs, docs + "/index.html"},
				{"/logo.png", "logo.png", "logo.png"},
				{"/logo.png/", "index.html", "index.html"},
				{"/" + other, "index.html", "index.html"},
				{"/" + other + "/", "index.html", "index.html"},
				{"/" + docs + "/" + other, "index.html", "index.html"},
				{"/" + docs + "/" + other + "/", "index.html", "index.html"},
			} {
				slashCheck(t, fmt.Sprintf("%s, %v", name, on), at, text, c.path, map[bool]string{false: c.off, true: c.on}[on])
			}
		}
	}
}

// Many a firebase.json has redirects that add or take off a slash. With the setting they lead
// nobody in a circle.
func TestSlashesInTheSitesOwnRedirects(t *testing.T) {
	one, two, plain := serveSiteWord(""), serveSiteWord(""), serveSiteWord("")
	text := slashFiles("add/"+one+".html", "add/"+two+"/index.html", "take/"+one+".html", "take/"+two+"/index.html", plain+".html", "add/"+one+"-old.html")
	dir := serveSiteDir(t, text)
	const routes = `"redirects": [{"source": "/add/:page", "destination": "/add/:page/"}, {"source": "/take/:page", "destination": "/take/:page", "type": 302}, {"regex": "/(?P<x>new)", "destination": "/PLAIN/"}, {"source": "/add/*-old", "destination": "/PLAIN"}, {"source": "/there/:page", "destination": "https://example.com/there/:page/"}]`
	for _, on := range []bool{false, true} {
		for name, at := range slashSites(t, dir, strings.ReplaceAll(fmt.Sprintf(`{"hosting": {%s, "trailingSlash": %v}}`, routes, on), "PLAIN", plain)) {
			for _, folder := range []string{"/add/", "/take/"} {
				for page, file := range map[string]string{one: one + ".html", two: two + "/index.html"} {
					for _, slash := range []string{"", "/"} {
						end, got := slashArrives(t, fmt.Sprintf("%s, %v", name, on), at, folder+page+slash)
						if got.status != http.StatusOK || got.body != text[folder[1:]+file] || strings.HasSuffix(end, "/") != on {
							t.Errorf("%s, %v: %s leads to %s, with %d %q, want the page with the slash that the setting says", name, on, folder+page+slash, end, got.status, got.body)
						}
					}
				}
			}
			// They count for nothing then, and the next one that fits does. One that leads to the same
			// path of another site is no circle.
			for path, want := range map[string]string{"/add/" + one + "-old": "/" + plain, "/there/" + one: "https://example.com/there/" + one + "/", "/there/" + one + "/": "https://example.com/there/" + one + "/"} {
				if got := serveSiteAsk(t, http.MethodGet, at, path); got.status != http.StatusMovedPermanently || got.header.Get("Location") != want {
					t.Errorf("%s, %v: GET %s: %d to %q, want 301 to %s", name, on, path, got.status, got.header.Get("Location"), want)
				}
			}
			// One that leads to another page is followed as it is written.
			if got := serveSiteAsk(t, http.MethodGet, at, "/new"); got.status != http.StatusMovedPermanently || got.header.Get("Location") != "/"+plain+"/" {
				t.Errorf("%s, %v: GET /new: %d to %q, want 301 to /%s/", name, on, got.status, got.header.Get("Location"), plain)
			}
			if end, got := slashArrives(t, name, at, "/new"); got.body != text[plain+".html"] {
				t.Errorf("%s, %v: /new leads to %s, with %d %q", name, on, end, got.status, got.body)
			}
		}
	}
}

// A redirect to the address itself counts for nothing wherever it is: at the home page, a file, a
// page with a space in its name, and where there is nothing at all.
func TestSlashesInRedirectsToThemselves(t *testing.T) {
	page, none, logo, host := serveSiteWord(""), serveSiteWord(""), serveSiteWord("")+".png", serveSiteWord("cdn")
	spaced, umlaut, app := serveSiteWord("a b "), serveSiteWord("ü"), serveSiteWord("")
	text := slashFiles("add/"+page+".html", "add/"+logo, "add/"+spaced+".html", "take/"+page+"/index.html", "take/"+logo, "take/"+spaced+"/index.html",
		spaced+".html", umlaut+"/index.html", "app.html", "add/deep/"+page+".html")
	dir := serveSiteDir(t, text)
	routes := fmt.Sprintf(`"redirects": [{"source": "/", "destination": "/"}, {"source": "/add/:x*", "destination": "/add/:x/"}, {"source": "/take/:x*", "destination": "/take/:x", "type": 302},
		{"source": "/%[1]s", "destination": "%[2]s/"}, {"source": "/%[3]s", "destination": "%[4]s", "type": 302}, {"source": "/app/:x", "destination": "/app/:x/"}, {"source": "/app", "destination": "/app/"},
		{"source": "/%[5]s/:x", "destination": "//%[5]s/:x"}, {"source": "/s/%[5]s/:x", "destination": "https://%[5]s/s/%[5]s/:x/"}, {"source": "/next/:x", "destination": "/next/:x/"}, {"source": "/next/:x", "destination": "/next/:x"}, {"source": "/next/*", "destination": "/add/%[6]s/", "type": 302}],
		"rewrites": [{"source": "/app/**", "destination": "/app.html"}]`, spaced, slashAddress(spaced), umlaut, slashAddress(umlaut), host, page)
	for _, on := range []bool{false, true} {
		end := map[bool]string{true: "/"}[on]
		for name, at := range slashSites(t, dir, fmt.Sprintf(`{"hosting": {%s, "trailingSlash": %v}}`, routes, on)) {
			name = fmt.Sprintf("%s, %v", name, on)
			slashCheck(t, name, at, text, "/", "index.html")
			for _, folder := range []string{"add/", "take/"} {
				slashCheck(t, name, at, text, "/"+folder+logo, folder+logo)
				for _, path := range []string{logo + "/", none, none + "/", none + "/" + none, none + "/" + none + "/"} {
					slashCheck(t, name, at, text, "/"+folder+path, "404")
				}
			}
			// Where a page is, the setting says where it is shown.
			for path, file := range map[string]string{
				"add/" + page: "add/" + page + ".html", "add/deep/" + page: "add/deep/" + page + ".html", "take/" + page: "take/" + page + "/index.html",
				"add/" + spaced: "add/" + spaced + ".html", "take/" + spaced: "take/" + spaced + "/index.html", spaced: spaced + ".html", umlaut: umlaut + "/index.html", "app": "app.html",
			} {
				for slash, there := range map[string]bool{"": !on, "/": on} {
					want := "->" + slashAddress(path) + end
					if there {
						want = file
					}
					slashCheck(t, name, at, text, slashAddress(path)+slash, want)
				}
			}
			for _, slash := range []string{"", "/"} {
				slashCheck(t, name, at, text, "/app/"+app+slash, "app.html")
				for path, want := range map[string]string{"/" + host + "/" + app: "//" + host + "/" + app, "/s/" + host + "/" + app: "https://" + host + "/s/" + host + "/" + app + "/", "/next/" + app: "/add/" + page + "/"} {
					status := map[bool]int{true: http.StatusFound, false: http.StatusMovedPermanently}[strings.HasPrefix(path, "/next")]
					if got := serveSiteAsk(t, http.MethodGet, at, path+slash); got.status != status || got.header.Get("Location") != want {
						t.Errorf("%s: GET %s: %d to %q, want %d to %s, which the config says", name, path+slash, got.status, got.header.Get("Location"), status, want)
					}
				}
			}
		}
	}
}

// Without the setting a site is as it was, and so is the release that a deploy makes of it.
func TestSlashesWithoutTheSetting(t *testing.T) {
	page, docs := serveSiteWord(""), serveSiteWord("")
	text := slashFiles(page+".html", docs+"/index.html")
	for name, at := range slashSites(t, serveSiteDir(t, text), `{"hosting": {"public": "dist"}}`) {
		for path, want := range map[string]string{"/": "index.html", "/" + page: page + ".html", "/" + page + "/": "404", "/" + docs: docs + "/index.html", "/" + docs + "/": docs + "/index.html"} {
			slashCheck(t, name, at, text, path, want)
		}
	}
	// Its redirects are followed too, wherever they lead.
	for name, at := range slashSites(t, serveSiteDir(t, text), `{"hosting": {"redirects": [{"source": "/`+page+`", "destination": "/`+page+`/"}, {"source": "/`+docs+`", "destination": "/`+docs+`", "type": 302}, {"source": "/", "destination": "/"}, {"source": "/x/:y", "destination": "/x/:y/", "type": 302}]}}`) {
		for path, want := range map[string]string{"/" + page: "301 /" + page + "/", "/" + page + "/": "301 /" + page + "/", "/" + docs: "302 /" + docs, "/" + docs + "/": "302 /" + docs, "/": "301 /", "/x/" + page: "302 /x/" + page + "/"} {
			if got := serveSiteAsk(t, http.MethodGet, at, path); fmt.Sprint(got.status, " ", got.header.Get("Location")) != want {
				t.Errorf("%s without the setting: GET %s: %d to %q, want %s", name, path, got.status, got.header.Get("Location"), want)
			}
		}
	}
	nc, _ := testenv.NATS(t)
	dir := serveSiteDir(t, map[string]string{"index.html": "home", "about.html": "about"})
	releases := map[string]string{}
	for setting, config := range map[string]string{"none": `{"redirects": [{"source": "/a", "destination": "/b"}]}`, "false": `{"redirects": [{"source": "/a", "destination": "/b"}], "trailingSlash": false}`, "true": `{"redirects": [{"source": "/a", "destination": "/b"}], "trailingSlash": true}`} {
		var out bytes.Buffer
		var said struct{ Release string }
		if err := hostingCmd([]string{"deploy", "www", dir, "-json", "-no-release", "-nats", nc.ConnectedUrl(), "-config", serveSiteConfig(t, config)}, &out, &memBlobs{objs: map[string][]byte{}}); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &said); err != nil || said.Release == "" {
			t.Fatalf("a deploy says %q: %v", out.String(), err)
		}
		releases[setting] = said.Release
	}
	if releases["none"] != "bb4314f53e670c66" || releases["false"] == releases["none"] || releases["true"] == releases["none"] || releases["true"] == releases["false"] {
		t.Errorf("the releases are %v, want bb4314f53e670c66 without the setting, as before there was one, and others with it", releases)
	}
}

// The setting belongs to the release: another deploy brings its own, and a rollback the old one.
func TestSlashesAreInTheRelease(t *testing.T) {
	nc, js := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	page := serveSiteWord("")
	dir := serveSiteDir(t, map[string]string{"index.html": "home", page + ".html": "a page"})
	run := func(args ...string) {
		t.Helper()
		var out bytes.Buffer
		if err := hostingCmd(append(args, "-nats", nc.ConnectedUrl()), &out, blobs); err != nil {
			t.Fatalf("flyerbase hosting %q: %v", args, err)
		}
	}
	at := ""
	want := func(what string, bare, slash int) {
		t.Helper()
		if at == "" {
			at = serveSiteHosted(t, js, blobs)
		}
		var a, b serveSiteAnswer
		for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
			a, b = serveSiteAsk(t, http.MethodGet, at, "/"+page), serveSiteAsk(t, http.MethodGet, at, "/"+page+"/")
			if a.status == bare && b.status == slash {
				return
			}
		}
		t.Fatalf("%s, /%s answers %d and /%[2]s/ %[4]d, want %d and %d", what, page, a.status, b.status, bare, slash)
	}
	config := func(setting string) string { return serveSiteConfig(t, `{"hosting": {`+setting+`}}`) }
	run("deploy", "www", dir, "-config", config(`"trailingSlash": false`))
	want("after a deploy with false", 200, 301)
	run("deploy", "www", dir, "-config", config(`"trailingSlash": true`))
	want("after a deploy with true", 301, 200)
	run("deploy", "www", dir, "-config", config(`"cleanUrls": true`))
	want("after a deploy without it", 200, 404)
	run("rollback", "www", "live")
	want("after a rollback to true", 301, 200)
}

// On this computer the setting shows on the next request, as all of the config does.
func TestSlashesWhileServing(t *testing.T) {
	page := serveSiteWord("")
	dir := serveSiteDir(t, map[string]string{"index.html": "home", page + ".html": "a page"})
	file := serveSiteConfig(t, `{"hosting": {}}`)
	at := serveSite(t, dir, "-config", file)
	for _, c := range []struct {
		setting     string
		bare, slash int
	}{{``, 200, 404}, {`"trailingSlash": true`, 301, 200}, {`"trailingSlash": false`, 200, 301}, {`"trailingSlash": "true"`, 500, 500}, {`"trailingSlash": true`, 301, 200}, {`"trailingSlash": null`, 500, 500}, {`"trailingSlash": false`, 200, 301}, {`"trailingSlash": 1`, 500, 500}, {``, 200, 404}} {
		if err := os.WriteFile(file, []byte(`{"hosting": {`+c.setting+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for path, status := range map[string]int{"/" + page: c.bare, "/" + page + "/": c.slash} {
			got := serveSiteAsk(t, http.MethodGet, at, path)
			if got.status != status || status == 500 && !strings.Contains(got.body, "trailingSlash") {
				t.Errorf("with {%s}, GET %s: %d %q, want %d", c.setting, path, got.status, got.body, status)
			}
			// A browser keeps a 301 for good if nobody says otherwise, and the next site here may be another.
			if got.header.Get("Cache-Control") != "no-cache" {
				t.Errorf("with {%s}, GET %s has the Cache-Control %q, want no-cache", c.setting, path, got.header.Get("Cache-Control"))
			}
		}
	}
	// A page that comes or goes counts at once.
	other := serveSiteWord("")
	serveSiteWrite(t, dir, "conf/firebase.json", `{"hosting": {"trailingSlash": true}}`)
	at = serveSite(t, dir, "-config", filepath.Join(dir, "conf", "firebase.json"))
	for _, there := range []bool{false, true, false} {
		if there {
			serveSiteWrite(t, dir, other+"/index.html", "new")
		} else if err := os.RemoveAll(filepath.Join(dir, other)); err != nil {
			t.Fatal(err)
		}
		if got := serveSiteAsk(t, http.MethodGet, at, "/"+other); got.status != map[bool]int{true: 301, false: 404}[there] {
			t.Errorf("GET /%s: %d, and that a page is there is %v", other, got.status, there)
		}
	}
}

// Nothing but true and false is a setting, and a deploy says so before it publishes anything.
func TestSlashesRefuseOtherValues(t *testing.T) {
	nc, _ := testenv.NATS(t)
	dir := serveSiteDir(t, map[string]string{"index.html": "home"})
	for _, value := range []string{`"true"`, `"false"`, `null`, `0`, `1`, `""`, `"` + serveSiteWord("") + `"`, `[]`, `[true]`, `{}`, `{"value": true}`} {
		for _, form := range []string{`{"hosting": {"public": "dist", "trailingSlash": %s}}`, `{"trailingSlash": %s}`} {
			file := serveSiteConfig(t, fmt.Sprintf(form, value))
			for _, more := range [][]string{nil, {"-channel", "pr-1"}, {"-no-release"}} {
				blobs := &memBlobs{objs: map[string][]byte{}}
				var out bytes.Buffer
				err := hostingCmd(append([]string{"deploy", "www", dir, "-nats", nc.ConnectedUrl(), "-config", file}, more...), &out, blobs)
				if err == nil || !strings.Contains(err.Error(), "trailingSlash") || out.Len() > 0 || len(blobs.objs) > 0 {
					t.Errorf("a deploy with "+form+": %v, it prints %q and stores %d things, want an error that names trailingSlash and nothing stored", value, err, out.String(), len(blobs.objs))
				}
			}
			if at, err := serveSiteStart(t, dir, "-addr", "127.0.0.1:0", "-config", file); err == nil || !strings.Contains(err.Error(), "trailingSlash") {
				t.Errorf("serve with "+form+": at %q, %v, want an error that names trailingSlash", value, at, err)
			}
		}
	}
	// And these two are fine.
	for _, value := range []string{"true", "false"} {
		var out bytes.Buffer
		if err := hostingCmd([]string{"deploy", "www", dir, "-nats", nc.ConnectedUrl(), "-config", serveSiteConfig(t, `{"hosting": {"trailingSlash": `+value+`}}`)}, &out, &memBlobs{objs: map[string][]byte{}}); err != nil {
			t.Errorf("a deploy with %s: %v", value, err)
		}
	}
}

// The docs say what the setting does, and no longer that a deploy stops at it.
func TestSlashesAreInTheDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/hosting.md")
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(raw), "")
	_, part, _ := strings.Cut(shown, "\n## What a firebase.json brings\n")
	part, _, _ = strings.Cut(part, "\n## ")
	row := ""
	for line := range strings.Lines(part) {
		if cells := strings.Split(line, "|"); len(cells) > 2 && strings.Contains(cells[1], "`trailingSlash`") {
			row += line
		}
	}
	says := strings.ReplaceAll(row, "`trailingSlash`", "")
	if row == "" || !strings.Contains(says, "slash") && !strings.Contains(says, "/`") || strings.Contains(row, "refused") || strings.Contains(row, "skipped") || !strings.Contains(row, "true") || !strings.Contains(row, "false") {
		t.Errorf("docs/hosting.md, under \"What a firebase.json brings\", has this on trailingSlash, want a row that says what true and false do:\n%s", row)
	}
}

// What a person sees: a site with the setting, and where its addresses lead.
func TestSlashesDemo(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "Home", "about.html": "About us", "team/index.html": "The team", "logo.png": "a picture"})
	stderr := os.Stderr
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = null
		t.Cleanup(func() { os.Stderr = stderr; _ = null.Close() })
	}
	for i, c := range []struct {
		setting string
		want    []string
	}{
		{"true", []string{"/ shows Home", "/about?from=mail goes to /about/?from=mail", "/about/ shows About us", "/team goes to /team/", "/team/ shows The team", "/logo.png shows a picture"}},
		{"false", []string{"/ shows Home", "/about?from=mail shows About us", "/about/ goes to /about", "/team shows The team", "/team/ goes to /team", "/logo.png shows a picture"}},
	} {
		if i > 0 {
			fmt.Println()
		}
		fmt.Printf("firebase.json: {\"hosting\": {\"public\": \"dist\", \"trailingSlash\": %s}}\n$ flyerbase hosting serve ./dist -config firebase.json\n", c.setting)
		at, err := serveSiteStart(t, dir, "-addr", "127.0.0.1:0", "-config", serveSiteConfig(t, `{"hosting": {"public": "dist", "trailingSlash": `+c.setting+`}}`))
		if err != nil {
			fmt.Println("flyerbase hosting:", err)
			t.Fatal("there is no site")
		}
		for _, want := range c.want {
			path, _, _ := strings.Cut(want, " ")
			got := serveSiteAsk(t, http.MethodGet, at, path)
			line := path + " shows " + got.body
			if to := slashTo(t, at, path, got); to != "" {
				line = path + " goes to " + to
			}
			fmt.Println(line)
			if line != want {
				t.Errorf("with %s: %s, want %s", c.setting, line, want)
			}
		}
	}
}
