package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// These tests stand on those of flyerbase hosting remove (hosting_remove_test.go): a preview
// that has ended is as one that was taken down.

// previewEnd is how a preview's end is written wherever it is.
const previewEnd = "2006-01-02T15:04:05Z"

var previewEnds = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(Z|[+-][0-9]{2}:?[0-9]{2})?`)

// previewArgs is the variable with which this test's own program is flyerbase hosting, with the
// arguments in it, with a directory as the store, and with its clock so many seconds from UTC.
const (
	previewArgs  = "FLYERBASE_TEST_HOSTING_EXPIRES_ARGS"
	previewStore = "FLYERBASE_TEST_HOSTING_EXPIRES_STORE"
	previewClock = "FLYERBASE_TEST_HOSTING_EXPIRES_CLOCK"
)

func init() {
	args, ok := os.LookupEnv(previewArgs)
	if !ok {
		return
	}
	if _, off := time.Now().Zone(); strconv.Itoa(off) != os.Getenv(previewClock) {
		fmt.Fprintf(os.Stderr, "this program is %d seconds from UTC, want %s", off, os.Getenv(previewClock))
		os.Exit(1)
	}
	if err := hostingCmd(strings.Split(args, "\n"), os.Stdout, dirBlobs(os.Getenv(previewStore))); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// previewZone makes a file that TZ can name, with the time zone of a rule as POSIX has them. A
// machine without a list of time zones takes it too. It also returns that zone.
func previewZone(t *testing.T, rule string) (file string, zone *time.Location) {
	t.Helper()
	header := func(version byte, times uint32) []byte { // of one kind of time, whose name has 4 bytes with its end
		z := append([]byte("TZif"), append([]byte{version}, make([]byte, 15)...)...)
		for _, n := range []uint32{0, 0, 0, times, 1, 4} {
			z = binary.BigEndian.AppendUint32(z, n)
		}
		return z
	}
	kind := []byte{0, 0, 0, 0, 0, 0, 'L', 'M', 'T', 0}
	// UTC until 1970, and the rule from then on.
	z := slices.Concat(header('2', 0), kind, header('2', 1), make([]byte, 8), []byte{0}, kind, []byte("\n"+rule+"\n"))
	file = filepath.Join(t.TempDir(), "zone")
	if err := os.WriteFile(file, z, 0o600); err != nil {
		t.Fatal(err)
	}
	zone, err := time.LoadLocationFromTZData("zone", z)
	if err != nil {
		t.Fatal(err)
	}
	return file, zone
}

// dirBlobs is a store in a directory.
type dirBlobs string

func (d dirBlobs) file(key string) string {
	return filepath.Join(string(d), strings.ReplaceAll(key, "/", "~"))
}

func (d dirBlobs) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return os.WriteFile(d.file(key), b, 0o600)
}

func (d dirBlobs) Get(_ context.Context, key string) ([]byte, error) {
	b, err := os.ReadFile(d.file(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, storage.ErrNotFound
	}
	return b, err
}

func (d dirBlobs) Head(ctx context.Context, key string) (int64, string, error) {
	b, err := d.Get(ctx, key)
	return int64(len(b)), "", err
}

// previews is what removals is, with deploys that say for how long.
type previews struct {
	*removals
	sites map[string][2]string // the directory and the config of the pages that say a text
}

func newPreviews(t *testing.T) *previews {
	t.Helper()
	p := &previews{removals: newRemovals(t), sites: map[string][2]string{}}
	p.here = true
	return p
}

// pages is a site whose pages say text, the same files each time: what removals.serves expects.
func (p *previews) pages(text string) (dir, config string) {
	p.Helper()
	if s, ok := p.sites[text]; ok {
		return s[0], s[1]
	}
	dir, config = p.TempDir(), filepath.Join(p.TempDir(), "firebase.json")
	for name, body := range map[string]string{
		filepath.Join(dir, "index.html"): text, filepath.Join(dir, "about.html"): "about " + text, filepath.Join(dir, "404.html"): "no such page of " + text,
		config: `{"redirects": [{"source": "/old", "destination": "/about"}], "rewrites": [{"source": "/api/**", "function": "hello"}]}`,
	} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			p.Fatal(err)
		}
	}
	p.sites[text] = [2]string{dir, config}
	return dir, config
}

// deploying is the arguments of a deploy of the pages that say text. What more there is comes
// first or last.
func (p *previews) deploying(site, channel, text string, more ...string) []string {
	p.Helper()
	dir, config := p.pages(text)
	args := []string{"deploy", site, dir, "-channel", channel, "-config", config}
	if rand.IntN(2) == 0 {
		return slices.Concat(args[:1], more, args[1:])
	}
	return append(args, more...)
}

// put deploys the pages that say text on a channel, and returns when that ends: zero if it doesn't.
func (p *previews) put(site, channel, text string, more ...string) time.Time {
	p.Helper()
	p.must(p.deploying(site, channel, text, more...)...)
	return p.end(site, channel)
}

// released is what the command prints of a move, or of a channel, as JSON.
type releasedJSON struct {
	Site, Channel, Release, PreviousRelease, RolledBackTo string
	Files                                                 int
	Expires                                               *string
}

func (p *previews) when(what string, expires *string) time.Time {
	p.Helper()
	if expires == nil {
		return time.Time{}
	}
	at, err := time.Parse(previewEnd, *expires)
	if err != nil {
		p.Fatalf("%s has the end %q, want one like %s", what, *expires, previewEnd)
	}
	return at
}

// all is a site's channels as the command lists them for programs, by name.
func (p *previews) all(site string) map[string]releasedJSON {
	p.Helper()
	var list []releasedJSON
	out := p.must("channels", site, "-json")
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		p.Fatalf("%v: %s", err, out)
	}
	is := map[string]releasedJSON{}
	for _, c := range list {
		is[c.Channel] = c
	}
	return is
}

// end is when a channel ends, zero if it doesn't. It checks that the event, the list for
// programs and the one for people all say the same.
func (p *previews) end(site, channel string) time.Time {
	p.Helper()
	c, ok := p.all(site)[channel]
	if !ok {
		p.Fatalf("the list of %s doesn't have %s", site, channel)
	}
	at := p.when("the list of channels", c.Expires)
	ev, _ := p.last(site, channel)
	data, _ := ev["data"].(map[string]any)
	inEvent, has := data["expires"]
	if has != (c.Expires != nil) || has && inEvent != any(*c.Expires) {
		p.Errorf("the event of %s has the end %v, and the list %v", channel, inEvent, c.Expires)
	}
	for line := range strings.Lines(p.must("channels", site)) {
		if f := strings.Fields(line); len(f) == 0 || f[0] != channel {
			continue
		}
		// Since when it is there, and its end.
		since, err := time.Parse(time.RFC3339, fmt.Sprint(ev["time"]))
		if err != nil {
			p.Fatal(err)
		}
		want := []string{since.UTC().Format(previewEnd)}
		if !at.IsZero() {
			want = append(want, *c.Expires)
		}
		times := previewEnds.FindAllString(line, -1)
		if slices.Sort(times); !slices.Equal(times, slices.Sorted(slices.Values(want))) {
			p.Errorf("the list for people says %q of %s, want the times %v", line, channel, want)
		}
	}
	return at
}

// lasting checks that an end is d after a command that ran between from and now, to the second.
func (p *previews) lasting(at, from time.Time, d time.Duration) {
	p.Helper()
	if early, late := from.Add(d-time.Second), time.Now().Add(d+time.Second); at.Before(early) || at.After(late) {
		p.Errorf("the end is %s, want one %s after the deploy, between %s and %s", at, d, early.UTC(), late.UTC())
	}
}

// moved publishes a move of a channel as somebody else than this command would: with an end, or
// without one, as all moves were before there were ends.
func (p *previews) moved(site, channel, release string, expires any, before ...string) {
	p.Helper()
	data := map[string]any{"site": site, "channel": channel, "release": release, "files": 3}
	for _, was := range before {
		data["previousRelease"] = was
	}
	if expires != nil {
		data["expires"] = expires
	}
	ev, err := event.New("dev.flyerbase.hosting.v1.released", "sites/"+site+"/channels/"+channel,
		event.Origin{Source: "//flyerbase/projects/" + p.env.Project + "/envs/" + p.env.Env + "/" + p.name(), AuthType: event.AuthSystem, AuthID: p.name(), Sensitivity: event.Internal}, data)
	if err != nil {
		p.Fatal(err)
	}
	body, err := json.Marshal(ev)
	if err != nil {
		p.Fatal(err)
	}
	if _, err := p.env.JS.Publish(p.Context(), p.env.Subject(site, channel), body, jetstream.WithMsgID(ev.ID)); err != nil {
		p.Fatal(err)
	}
}

// ending is what a preview shows, and until when.
type ending struct {
	text string
	at   time.Time
}

// firstEnd is when the first of some previews ends.
func firstEnd(hosts map[string]ending) time.Time {
	return slices.MinFunc(slices.Collect(maps.Values(hosts)), func(a, b ending) int { return a.at.Compare(b.at) }).at
}

// showing waits until each of some servers shows all of these previews, or the first of them ends.
// It returns what isn't as it should be then.
func (p *previews) showing(webs []string, hosts map[string]ending) string {
	p.Helper()
	for end := firstEnd(hosts); ; time.Sleep(10 * time.Millisecond) {
		wrong := ""
		for i, web := range webs {
			for host, e := range hosts {
				if res, body := p.ask(web, host, "/", ""); res.StatusCode != http.StatusOK || body != e.text {
					wrong = fmt.Sprintf("server %d has %d %q for %s, which is there until %s", i, res.StatusCode, body, host, e.at)
				}
			}
		}
		if wrong == "" || !time.Now().Before(end) {
			return wrong
		}
	}
}

// goingDown asks for previews on some servers until all of them have ended: none is gone before its
// end, and each is within a second.
func (p *previews) goingDown(webs []string, hosts map[string]ending) {
	p.Helper()
	for left := len(webs) * len(hosts); left > 0; time.Sleep(20 * time.Millisecond) {
		left = 0
		for i, web := range webs {
			for host, e := range hosts {
				began := time.Now()
				res, body := p.ask(web, host, "/", "")
				switch {
				case time.Now().Before(e.at) && (res.StatusCode != http.StatusOK || body != e.text):
					p.Fatalf("server %d has %d %q for %s, %s before its end", i, res.StatusCode, body, host, time.Until(e.at))
				case !began.Before(e.at.Add(time.Second)) && res.StatusCode != http.StatusNotFound:
					p.Fatalf("server %d still has %d %q for %s, %s after its end", i, res.StatusCode, body, host, time.Since(e.at))
				case res.StatusCode != http.StatusNotFound:
					left++
				}
			}
		}
	}
}

// From its end on a preview is gone, whatever was deployed there how, on every server and in the
// list, and nothing else is. Nobody has to do anything for it.
func TestPreviewEndsByItself(t *testing.T) {
	t.Parallel()
	p := newPreviews(t)
	site := p.name()
	shop := site + "x" // the same name and one letter more
	main, first, next := p.text("main"), p.text("first"), p.text("next")
	www, own := "www."+p.name()+".example.org", p.name()+".example.com"
	p.hosts = map[string]hosting.Target{www: {Site: site, Channel: "live"}, own: {Site: site, Channel: "ends"}}
	webs := []string{p.server()}
	release := map[string]string{}
	for _, text := range []string{first, next, main} {
		p.put(site, "live", text)
		release[text] = p.all(site)["live"].Release
	}
	p.put(shop, "ends", first)
	stay := map[string]string{"live": main, "longer": first, "for-good": first, "next": next, "next-long": next, "early": next}

	// All of these get their ends, and are looked at, before the first of them has come. A machine
	// that is too slow for it gets more time.
	var ends map[string]ending
	var moves uint64
	for lasts := time.Second; ; lasts *= 2 {
		end := func(at time.Time) string { return at.Format(previewEnd) }
		at := time.Now().UTC().Truncate(time.Second).Add(lasts + time.Second)
		over, later, hour := end(at.Add(-time.Hour)), at.Add(time.Second), end(at.Add(time.Hour))
		p.moved(site, "shorter", release[first], hour)
		p.moved(site, "shorter", release[first], end(at))
		p.moved(site, "extended", release[first], end(at))
		p.moved(site, "extended", release[first], end(later))
		p.moved(site, "again", release[next], over) // it has ended once
		p.moved(site, "again", release[first], end(at))
		// The end that these had at first isn't theirs any more.
		for _, channel := range []string{"longer", "for-good", "next", "next-long", "early"} {
			p.moved(site, channel, release[first], end(at))
		}
		p.moved(site, "longer", release[first], hour)
		p.moved(site, "for-good", release[first], nil)
		p.moved(site, "next", release[next], nil)
		p.moved(site, "next-long", release[next], hour)
		p.must("remove", site, "early")
		p.moved(site, "early", release[next], nil)
		// And as people do it.
		soon := []string{"-expires", fmt.Sprintf("%ds", lasts/time.Second+1)}
		p.put(site, "gone", first, soon...)
		p.must("remove", site, "gone") // before its end, as ever
		p.put(site, "moves", first)
		p.must(p.deploying(site, "moves", next, soon...)...)
		p.must("rollback", site, "moves") // which leaves its end as it is
		p.must(p.deploying(site, "ends", first, soon...)...)

		webs = append(webs, p.server()) // one that starts while they are all there
		all := p.all(site)
		ends = map[string]ending{p.at(site, "shorter"): {first, at}, p.at(site, "extended"): {first, later}, p.at(site, "again"): {first, at}}
		for host, channel := range map[string]string{p.at(site, "ends"): "ends", own: "ends", p.at(site, "moves"): "moves"} {
			if c, there := all[channel]; there {
				ends[host] = ending{first, p.when("the list", c.Expires)}
			}
		}
		left := time.Until(firstEnd(ends))
		wrong := p.showing(webs, ends)
		moves = p.moves()
		if time.Now().Before(firstEnd(ends)) {
			want := slices.Sorted(maps.Keys(stay))
			if want = append(want, "again", "ends", "extended", "moves", "shorter"); !slices.Equal(slices.Sorted(maps.Keys(all)), slices.Sorted(slices.Values(want))) {
				t.Errorf("before any of them has ended the channels are %v, want %v", slices.Sorted(maps.Keys(all)), want)
			}
			break
		}
		if left > 2*time.Second || lasts > 8*time.Second {
			t.Fatalf("within %s: %s", left, wrong)
		}
	}
	p.goingDown(webs, ends)

	p.has(site, slices.Collect(maps.Keys(stay))...)
	webs = []string{webs[0], webs[len(webs)-1], p.server()} // and one that starts after the end
	for _, web := range webs {
		for host := range ends {
			if res, body := p.ask(web, host, "/", ""); res.StatusCode != http.StatusNotFound {
				t.Errorf("%s has %d %q after its end", host, res.StatusCode, body)
			}
		}
		p.down(web, p.at(site, "ends"), first)
		p.down(web, own, first)
		for channel, text := range stay {
			p.serves(web, p.at(site, channel), text)
		}
		p.serves(web, www, main)
		p.serves(web, p.at(shop, "ends"), first)
		// It says what it says of one that was taken down, word for word.
		for _, path := range []string{"/", "/about", "/nothing", "/old", "/api/x"} {
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
				is, body := p.send(method, web, p.at(site, "ends"), path, "")
				want, says := p.send(method, web, p.at(site, "gone"), path, "")
				is.Header.Del("Date")
				want.Header.Del("Date")
				if is.StatusCode != want.StatusCode || body != says || fmt.Sprint(is.Header) != fmt.Sprint(want.Header) {
					t.Errorf("%s %s of a preview that has ended is %d %q with %v, and of one that was taken down %d %q with %v", method, path, is.StatusCode, body, is.Header, want.StatusCode, says, want.Header)
				}
			}
		}
	}
	if after := p.moves(); after != moves {
		t.Errorf("the stream had %d events before the end, and has %d after it", moves, after)
	}
}

// What the stream says is what holds, whoever published it: a preview whose end is over is gone,
// also for a server that starts now, one with an end to come is there, and one from before there
// were ends has none.
func TestPreviewEndIsInTheEvent(t *testing.T) {
	p := newPreviews(t)
	site, page := p.name(), p.text("page")
	p.put(site, "live", page)
	release := p.all(site)["live"].Release
	over, soon := time.Now().UTC().Add(-time.Duration(2+rand.IntN(1e6))*time.Second), time.Now().UTC().Add(time.Duration(60+rand.IntN(1e6))*time.Second)
	web := p.server()
	p.moved(site, "over", release, over.Format(previewEnd))
	p.moved(site, "to-come", release, soon.Format(previewEnd))
	p.moved(site, "from-before", release, nil)
	p.has(site, "live", "to-come", "from-before")
	if at := p.end(site, "to-come"); !at.Equal(soon.Truncate(time.Second)) {
		t.Errorf("the list has the end %s, and the event %s", at, soon.Format(previewEnd))
	}
	if at := p.end(site, "from-before"); !at.IsZero() {
		t.Errorf("a preview from before there were ends has one: %s", at)
	}
	for _, web := range []string{web, p.server()} {
		p.serves(web, p.at(site, "from-before"), page)
		p.serves(web, p.at(site, "to-come"), page)
		p.down(web, p.at(site, "over"), page)
	}
	// Another one can end first, and a later move takes the end away.
	p.moved(site, "to-come", release, over.Format(previewEnd))
	p.moved(site, "over", release, nil)
	for _, web := range []string{web, p.server()} {
		p.down(web, p.at(site, "to-come"), page)
		p.serves(web, p.at(site, "over"), page)
	}
	p.has(site, "live", "over", "from-before")
	// A site can lose its last preview like that, and a server that starts has nothing to wait for.
	shop := p.name()
	p.moved(shop, "over", release, over.Format(previewEnd))
	p.has(shop)
	p.down(p.server(), p.at(shop, "over"), page)
}

// A preview that has ended is as one that was taken down for every command.
func TestPreviewThatHasEnded(t *testing.T) {
	p := newPreviews(t)
	site, first, page := p.name(), p.text("first"), p.text("page")
	p.put(site, "live", page)
	p.put(site, "pr-1", first)
	release, before := p.all(site)["live"].Release, p.all(site)["pr-1"].Release
	over := time.Now().UTC().Add(-time.Hour).Format(previewEnd)
	web := p.server()
	ended := func(channel string) {
		t.Helper()
		p.moved(site, channel, before, nil)
		p.moved(site, channel, release, over, before)
		p.down(web, p.at(site, channel), page)
	}
	ended("ended")
	moves := p.moves()
	never := "never-" + p.name()
	for _, command := range []string{"remove", "rollback"} {
		_, want := p.run(command, site, never)
		out, err := p.run(command, site, "ended")
		if want == nil || err == nil || err.Error() != strings.ReplaceAll(want.Error(), never, "ended") {
			t.Errorf("%s says %q, %v of a preview that has ended, want what it says of one that never was: %v", command, out, err, want)
		}
	}
	if after := p.moves(); after != moves {
		t.Errorf("the stream had %d events before, and has %d now", moves, after)
	}
	if at, err := p.env.Current(p.Context(), site, "ended"); !errors.Is(err, hosting.ErrNotFound) {
		t.Errorf("hosting.Env.Current of a preview that has ended is %+v, %v, want ErrNotFound", at, err)
	}
	if out := p.must("history", site, "ended"); !strings.Contains(out, before) || !strings.Contains(out, release) {
		t.Errorf("its history doesn't have what it served, %s and %s:\n%s", before, release, out)
	}

	// One that was taken down before its end has none when it is back.
	p.put(site, "early", first, "-expires", "2h")
	p.must("remove", site, "early")
	p.must("release", site, "early", release)
	if at := p.end(site, "early"); !at.IsZero() {
		t.Errorf("a preview that was taken down is back with the end %s", at)
	}

	// The next deploy brings it back, with the same files too, and so does a release or a rollback
	// to one that is named. It has the end that this deploy gives it, or none, and nothing before it.
	for i, back := range []struct {
		args []string
		text string
		ends bool
	}{
		{p.deploying(site, "", page), page, false},
		{p.deploying(site, "", page, "-expires", "3h"), page, true},
		{p.deploying(site, "", first), first, false},
		{[]string{"release", site, "", release}, page, false},
		{[]string{"rollback", site, "", before}, first, false},
	} {
		channel := fmt.Sprintf("back-%d", i)
		ended(channel)
		args := slices.Clone(back.args)
		if args[0] == "deploy" {
			args[slices.Index(args, "-channel")+1] = channel
		} else {
			args[2] = channel
		}
		p.must(args...)
		p.serves(web, p.at(site, channel), back.text)
		p.serves(p.server(), p.at(site, channel), back.text)
		if at := p.end(site, channel); at.IsZero() == back.ends {
			t.Errorf("%v: the preview is back with the end %s", args, at)
		}
		if was := p.all(site)[channel].PreviousRelease; was != "" {
			t.Errorf("%v: the preview is back, and says that it served %s before, want nothing, as after it was taken down", args, was)
		}
		if out, err := p.run("rollback", site, channel); err == nil {
			t.Errorf("%v: the preview is back, and a rollback without a release goes to what it was before its end: %s", args, out)
		}
	}
}

// The command prints when a preview ends, and the list shows it. It is that long after the deploy.
func TestPreviewSaysWhenItEnds(t *testing.T) {
	p := newPreviews(t)
	site := p.name()
	// Any number up to a hundred years, for any preview: only the channel live has no end.
	for unit, lasts := range map[string]time.Duration{"d": 24 * time.Hour, "h": time.Hour, "m": time.Minute, "s": time.Second} {
		most := int64(100*365*24*time.Hour) / int64(lasts)
		for i, n := range []int64{2 + rand.Int64N(364), 366 + rand.Int64N(3000), most/2 + rand.Int64N(most/2)} {
			site, channel := []string{site, "live", "alive"}[i], []string{"live-2", "alive", "livestream"}[rand.IntN(3)]
			from := time.Now()
			p.lasting(p.put(site, channel, "page", "-expires", fmt.Sprint(n, unit)), from, time.Duration(n)*lasts)
		}
	}
	for i, c := range []struct {
		expires string
		lasts   time.Duration
	}{
		{"7d", 7 * 24 * time.Hour}, {"12h", 12 * time.Hour}, {"90s", 90 * time.Second}, {"45m", 45 * time.Minute}, {"1d", 24 * time.Hour}, {"365d", 365 * 24 * time.Hour},
		{fmt.Sprintf("%dh", 25+rand.IntN(5000)), 0}, {fmt.Sprintf("%dm", 61+rand.IntN(50000)), 0}, {fmt.Sprintf("%ds", 86401+rand.IntN(500000)), 0},
	} {
		if c.lasts == 0 {
			var err error
			if c.lasts, err = time.ParseDuration(c.expires); err != nil {
				t.Fatal(err)
			}
		}
		channel, text := fmt.Sprintf("pr-%d", i), p.text("page")
		from := time.Now()
		out := p.must(p.deploying(site, channel, text, "-expires", c.expires)...)
		at := p.end(site, channel)
		if at.IsZero() {
			t.Errorf("-expires %s gives the preview no end", c.expires)
			continue
		}
		p.lasting(at, from, c.lasts)
		if got := previewEnds.FindAllString(out, -1); !slices.Equal(got, []string{at.Format(previewEnd)}) {
			t.Errorf("deploy -expires %s prints the times %v, want when it ends, %s:\n%s", c.expires, got, at.Format(previewEnd), out)
		}
		// Once more, within the same second as a rule: then there may be nothing to publish, and
		// the command says no less.
		from = time.Now()
		var said releasedJSON
		if out := p.must(p.deploying(site, channel, text, "-json", "-expires="+c.expires)...); json.Unmarshal([]byte(out), &said) != nil || said.Expires == nil {
			t.Errorf("deploy -json -expires %s says %s, want its end as expires", c.expires, out)
			continue
		}
		p.lasting(p.when("deploy -json", said.Expires), from, c.lasts)
		if at := p.end(site, channel); at.Format(previewEnd) != *said.Expires || said.Site != site || said.Channel != channel || said.Release != p.all(site)[channel].Release {
			t.Errorf("deploy -json says %+v, and the list has the end %s", said, at)
		}
		out = p.must(p.deploying(site, channel, text, "-expires", c.expires)...)
		if got, at := previewEnds.FindAllString(out, -1), p.end(site, channel).Format(previewEnd); !slices.Equal(got, []string{at}) {
			t.Errorf("deploy -expires %s prints the times %v the next time, want when it ends, %s:\n%s", c.expires, got, at, out)
		}
	}
	// One without an end says nothing of any.
	for _, channel := range []string{"live", "for-good"} {
		out := p.must(p.deploying(site, channel, "page")...) + p.must(p.deploying(site, channel, "another", "-json")...)
		if at := p.end(site, channel); !at.IsZero() || previewEnds.MatchString(out) || strings.Contains(out, "expires") {
			t.Errorf("%s was deployed without an end, and has the end %s: %s", channel, at, out)
		}
	}
}

// The end is in UTC wherever the command runs, so that everybody reads the same, and a day has 24
// hours, also where the clocks change meanwhile.
func TestPreviewEndsInUTC(t *testing.T) {
	p := newPreviews(t)
	site, store := p.name(), t.TempDir()
	for zone, expires := range map[string][]string{
		"<-0930>9:30":            {"2h"},
		"EST5EDT,M3.2.0,M11.1.0": {"90d", "180d", "270d"}, // on any day of a year one of these is in the other half of it
	} {
		file, there := previewZone(t, zone)
		_, clock := time.Now().In(there).Zone()
		far := func(args ...string) string {
			t.Helper()
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), self)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(), "TZ=" + file, previewClock + "=" + strconv.Itoa(clock),
				previewStore + "=" + store, previewArgs + "=" + strings.Join(append(args, "-nats", p.nats, "-project", p.env.Project, "-env", p.env.Env), "\n")}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %v: %s", args, err, out)
			}
			return string(out)
		}
		for _, lasts := range expires {
			channel, from := "pr-"+lasts, time.Now()
			out := far(p.deploying(site, channel, "page", "-expires", lasts)...)
			at := p.end(site, channel)
			d, err := time.ParseDuration(strings.ReplaceAll(lasts, "0d", "0h"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(lasts, "d") {
				d *= 24
			}
			p.lasting(at, from, d)
			if got := previewEnds.FindAllString(out, -1); !slices.Equal(got, []string{at.Format(previewEnd)}) {
				t.Errorf("in the time zone %s deploy prints the times %v, want %s:\n%s", zone, got, at.Format(previewEnd), out)
			}
		}
		if here, out := p.must("channels", site), far("channels", site); out != here {
			t.Errorf("in the time zone %s the list is\n%s\nwant it as it is here\n%s", zone, out, here)
		}
	}
}

// What isn't a whole number of days, hours, minutes or seconds is refused, before anything is
// stored or published, and so is an end for the site itself.
func TestPreviewRefusesOtherEnds(t *testing.T) {
	p := newPreviews(t)
	site, page := p.name(), p.text("page")
	p.put(site, "live", page)
	at := p.put(site, "pr-1", page, "-expires", "5h")
	moves, stored := p.moves(), len(p.blobs.objs)
	refused := func(what string, args []string, says string) {
		t.Helper()
		out, err := p.run(args...)
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %q, %v, want an error that has %q", what, out, err, says)
		}
		if now, objects := p.moves(), len(p.blobs.objs); now != moves || objects != stored {
			t.Fatalf("%s: %d events and %d objects before, and %d and %d now", what, moves, stored, now, objects)
		}
	}
	for _, bad := range []string{
		"", " ", "0", "0d", "0h", "0m", "0s", "00s", "-1d", "-90s", "+7d", "7", "90", "d", "s", "1.5h", ".5d", "1e3s", "7 d", " 7d", "7d ", "7D", "12H", "7dd", "7d12h", "1h30m",
		"7w", "1y", "100ms", "5us", "5ns", "7days", "1day", "never", "2030-01-01", "2030-01-01T00:00:00Z", "0x10s", "1_000s", "٧d", "７d", "7d\n",
		"18446744073709551617s", "18446744073709551616d", "9223372036854775808s", "340282366920938463463374607431768211457h", "99999999999999999999999999d",
	} {
		says := p.text("new")
		for _, channel := range []string{"pr-1", "pr-2"} {
			refused(fmt.Sprintf("-expires %q", bad), p.deploying(site, channel, says, "-expires", bad), "expires")
		}
		refused(fmt.Sprintf("-expires=%q", bad), p.deploying(site, "pr-1", says, "-expires="+bad), "expires")
	}
	for _, good := range []string{"7d", "1s", "2000d"} {
		dir, config := p.pages(p.text("new"))
		refused("live with an end", []string{"deploy", site, dir, "-config", config, "-expires", good}, "live") // which is where a deploy goes by itself
		refused("-channel live with an end", []string{"deploy", site, dir, "-config", config, "-channel", "live", "-expires", good}, "live")
		refused("-channel live with an end, for a site that isn't there yet", []string{"deploy", p.name(), dir, "-config", config, "-expires", good, "-channel=live"}, "live")
	}
	p.has(site, "live", "pr-1")
	if now := p.end(site, "pr-1"); !now.Equal(at) {
		t.Errorf("the preview had the end %s, and has %s now", at, now)
	}
	// So long that a date can't say it, or that it is too much for a number: refused, or right.
	for _, long := range []string{"106752d", "200000d", "3000000d", "9999999999d", "9223372036854775807s", "9223372037s", "2562048h", "153722868m"} {
		channel := "long-" + long
		from, args := time.Now(), p.deploying(site, channel, p.text("new"), "-expires", long)
		moves, stored = p.moves(), len(p.blobs.objs)
		if _, err := p.run(args...); err != nil {
			refused("-expires "+long, args, "expires")
			continue
		}
		var n int64
		var unit rune
		if _, err := fmt.Sscanf(long, "%d%c", &n, &unit); err != nil {
			t.Fatal(err)
		}
		seconds := float64(n) * map[rune]float64{'d': 86400, 'h': 3600, 'm': 60, 's': 1}[unit]
		if at := p.end(site, channel); seconds > 8000*365*86400 || float64(at.Unix()-from.Unix()) < seconds-2 || float64(at.Unix()-from.Unix()) > seconds+30 {
			t.Errorf("-expires %s gives the end %s, want one %.0f seconds from now, or an error", long, at, seconds)
		}
	}
}

// Moving a preview to another release leaves its end as it is, and a deploy sets it anew, with
// the same files too. A rollback goes to the release before, however often the same was deployed.
func TestPreviewKeepsItsEnd(t *testing.T) {
	p := newPreviews(t)
	site, main, first, page := p.name(), p.text("main"), p.text("first"), p.text("page")
	p.put(site, "live", main)
	p.put(site, "pr-1", first)
	one := p.all(site)["pr-1"].Release
	at := p.put(site, "pr-1", page, "-expires", "9h")
	two := p.all(site)["pr-1"].Release
	web := p.server()
	is := func(what, release, was, text string) {
		t.Helper()
		c := p.all(site)["pr-1"]
		if now := p.end(site, "pr-1"); !now.Equal(at) || c.Release != release || c.PreviousRelease != was {
			t.Errorf("%s: release %s after %s with the end %s, want %s after %s with %s", what, c.Release, c.PreviousRelease, now, release, was, at)
		}
		p.serves(web, p.at(site, "pr-1"), text)
	}
	is("a deploy", two, one, page)
	for _, move := range []struct {
		args                     []string
		release, was, back, text string
	}{
		{[]string{"rollback", site, "pr-1"}, one, two, one, first},
		{[]string{"release", site, "pr-1", two}, two, one, "", page},
		{[]string{"rollback", site, "pr-1", one}, one, two, one, first},
		{[]string{"rollback", site, "pr-1", two}, two, one, two, page},
	} {
		var said releasedJSON
		out := p.must(append(move.args, "-json")...)
		if err := json.Unmarshal([]byte(out), &said); err != nil || said.Release != move.release || said.RolledBackTo != move.back || !p.when("the move", said.Expires).Equal(at) {
			t.Errorf("%v says %s, want release %s with the end %s", move.args, out, move.release, at.Format(previewEnd))
		}
		is(fmt.Sprint(move.args), move.release, move.was, move.text)
	}
	moves := p.moves()
	p.must("release", site, "pr-1", two) // which it has
	if after := p.moves(); after != moves {
		t.Errorf("a release that the preview has already is %d new events", after-moves)
	}
	is("a release that it has", two, one, page)

	// The same files once more: only the end is new.
	for _, again := range []struct {
		expires []string
		lasts   time.Duration
	}{{[]string{"-expires", "5d"}, 5 * 24 * time.Hour}, {[]string{"-expires", "1h"}, time.Hour}, {nil, 0}, {[]string{"-expires", "2h"}, 2 * time.Hour}} {
		from := time.Now()
		if at = p.put(site, "pr-1", page, again.expires...); again.lasts > 0 {
			p.lasting(at, from, again.lasts)
		} else if !at.IsZero() {
			t.Errorf("a deploy without -expires leaves the end %s", at)
		}
		is(fmt.Sprintf("the same files with %v", again.expires), two, one, page)
	}
	p.must("rollback", site, "pr-1")
	is("a rollback after the same files came several times", one, two, first)
	at = p.put(site, "pr-1", page)
	if is("other files without an end", two, one, page); !at.IsZero() {
		t.Errorf("a deploy of other files without -expires leaves the end %s", at)
	}

	// Without an end before and after there is nothing to say, as ever.
	p.put(site, "pr-2", page)
	moves = p.moves()
	p.put(site, "pr-2", page)
	if after := p.moves(); after != moves {
		t.Errorf("the same files without an end are %d new events", after-moves)
	}
	// The end is the preview's, not the release's: others can get this release, and stay.
	at = p.put(site, "pr-1", page, "-expires", "1h")
	for _, channel := range []string{"live", "pr-3"} {
		p.must("release", site, channel, two)
		if got := p.end(site, channel); !got.IsZero() || p.all(site)[channel].Release != two {
			t.Errorf("%s has the release of a preview now, and the end %s: %+v", channel, got, p.all(site))
		}
		p.serves(web, p.at(site, channel), page)
	}
	if c := p.all(site); c["pr-1"].Release != two || c["pr-2"].Release != two {
		t.Errorf("the same files with an end and without one are the releases %s and %s, want %s", c["pr-1"].Release, c["pr-2"].Release, two)
	}
}

// Whoever sets a preview's end after somebody else moved it, without having seen that, is told so,
// and changes nothing.
func TestPreviewEndOfWhatItHasSeen(t *testing.T) {
	p := newPreviews(t)
	site, page, next := p.name(), p.text("page"), p.text("next")
	p.put(site, "live", next)
	release := p.all(site)["live"].Release
	for name, c := range map[string]struct {
		late, quick func(channel string) []string
		ends        time.Duration
	}{
		"a new end after a release": {
			func(c string) []string { return p.deploying(site, c, page, "-expires", "1h") },
			func(c string) []string { return []string{"release", site, c, release} }, 4 * time.Hour,
		},
		"no end any more after a new one": {
			func(c string) []string { return p.deploying(site, c, page) },
			func(c string) []string { return p.deploying(site, c, page, "-expires", "2h") }, 2 * time.Hour,
		},
		"a release after a new end": {
			func(c string) []string { return []string{"release", site, c, release} },
			func(c string) []string { return p.deploying(site, c, page, "-expires", "3h") }, 3 * time.Hour,
		},
	} {
		t.Run(name, func(t *testing.T) {
			channel, from := p.name(), time.Now()
			p.put(site, channel, page, "-expires", "4h")
			before := len(p.kept(site, channel))
			at, did := p.inBetween(site, channel, func() error { _, err := p.run(c.quick(channel)...); return err })
			out, err := p.runAt(at, c.late(channel)...)
			select {
			case failed := <-did:
				if failed != nil {
					t.Fatalf("%v: %v", c.quick(channel), failed)
				}
			default:
				t.Fatalf("%v says %q, %v, and published nothing", c.late(channel), out, err)
			}
			if err == nil {
				t.Errorf("%v says %q, though %v came first, want an error", c.late(channel), out, c.quick(channel))
			}
			if got := p.kept(site, channel); len(got) != before+1 {
				t.Errorf("the channel had %d events, and has %d now, want the one of %v", before, len(got), c.quick(channel))
			}
			p.lasting(p.end(site, channel), from, c.ends)
		})
	}
}

// Whoever asks the command what it can do is told, and so is who reads about it.
func TestPreviewEndIsInTheHelp(t *testing.T) {
	if out, err := hostingProgram(t, "-h"); !strings.Contains(out+fmt.Sprint(err), "-expires") {
		t.Errorf("flyerbase hosting -h doesn't name -expires:\n%s%v", out, err)
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "hosting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docs), "-expires") {
		t.Error("docs/hosting.md doesn't say how a preview gets an end")
	}
}

// What a person sees: a preview that takes itself down. It runs alone, so that what is printed
// meanwhile is the demo's.
func TestPreviewEndsDemo(t *testing.T) {
	p := newPreviews(t)
	p.preview = "preview.example"
	p.put("www", "live", "<h1>Our shop</h1>")
	web := p.server()
	p.serves(web, p.at("www", "live"), "<h1>Our shop</h1>")
	t.Run("www", func(t *testing.T) { // on its own, without what the helpers log at the end
		defer func(whole *testing.T) { p.T = whole }(p.T)
		p.T = t
		for _, lasts := range []string{"2s", "5s", "15s"} {
			said, wrong, inTime := p.tellsOfIts(web, lasts)
			if !inTime && lasts != "15s" {
				continue // a slow machine: the preview had ended before all of it was shown
			}
			fmt.Print(said)
			if wrong != "" {
				t.Fatal(wrong)
			}
			break
		}
		p.has("www", "live")
	})
}

// tellsOfIts is what somebody sees who deploys a preview that ends, before that and after it, and
// what is wrong with that. It isn't in time if the end came before all was shown.
func (p *previews) tellsOfIts(web, lasts string) (said, wrong string, inTime bool) {
	p.Helper()
	const page = "<h1>Our shop, with the new logo</h1>"
	quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		p.Fatal(err)
	}
	defer func() { _ = quiet.Close() }()
	hosting := func(args ...string) error {
		defer func(stderr *os.File) { os.Stderr = stderr }(os.Stderr)
		os.Stderr = quiet // where a command that doesn't know -expires prints all that it does know
		out, err := p.run(args...)
		if said += out; err != nil {
			first, _, _ := strings.Cut(err.Error(), "\n")
			said += first + "\n"
		}
		return err
	}
	show := func() (shows []string) {
		said += "$ flyerbase hosting channels www\n"
		if err := hosting("channels", "www"); err != nil {
			wrong = err.Error()
		}
		for _, channel := range []string{"pr-12", "live"} {
			_, body := p.ask(web, p.at("www", channel), "/", "")
			shows = append(shows, strings.TrimSpace(body))
			said += fmt.Sprintf("http://%s/ shows: %s\n", p.at("www", channel), strings.TrimSpace(body))
		}
		return shows
	}
	said = "$ flyerbase hosting deploy www ./dist -channel pr-12 -expires " + lasts + "\n"
	if err := hosting(p.deploying("www", "pr-12", page, "-expires", lasts)...); err != nil {
		said += "\n"
		show()
		return said, "the deploy: " + err.Error(), true
	}
	said += "\n"
	c, there := p.all("www")["pr-12"]
	if !there {
		return said, "the preview isn't in the list", false
	}
	host, end := p.at("www", "pr-12"), p.when("the list", c.Expires)
	wrong = p.showing([]string{web}, map[string]ending{host: {page, end}})
	if shows := show(); shows[0] != page {
		wrong = "the preview shows " + shows[0]
	}
	inTime = time.Now().Before(end)
	time.Sleep(time.Until(end))
	said += fmt.Sprintf("\n# %s, and nobody did anything\n", end.Format(previewEnd))
	p.goingDown([]string{web}, map[string]ending{host: {page, end}})
	if shows := show(); shows[0] == page || shows[1] != "<h1>Our shop</h1>" {
		wrong = fmt.Sprintf("after the end the preview shows %s, and the site %s", shows[0], shows[1])
	}
	return said, wrong, inTime
}
