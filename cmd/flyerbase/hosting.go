package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/storage"
)

const hostingUsage = `usage: flyerbase hosting [flags] <command>

  serve <dir>                        try dir on this computer, as a deploy would publish it
  deploy <site> <dir>                upload dir as a release and point -channel at it
  release <site> <channel> <release> point a channel at a stored release
  rollback <site> <channel> [release] point a channel back (default: its previous release)
  diff <site> <channel> [release]    say what that rollback would change, and change nothing
  remove <site> <channel>            take a preview channel down, never live
  channels <site>                    list channels and the release each serves
  history <site> <channel>           list a channel's kept moves and removals, oldest first

serve and deploy read -config, a site config or a whole firebase.json, for
redirects, rewrites and headers. If that has a list of sites, deploy takes the
one with <site> as its site or target, and serve the one that -site names.
serve listens on -addr (localhost:5000) and needs no NATS and no bucket; what
changes in dir shows on the next reload.
For deploy, use -channel pr-12 for a preview, and -no-release to upload only.
-expires 7d makes the preview end by itself that long after the deploy: a whole
number of d, h, m or s, never for live. Each deploy sets the end anew, without
-expires to none; release and rollback leave it as it is.
With -dry-run, deploy only says what it would change on the channel: the files
that are new, changed or gone, and which rules differ. It uploads and moves
nothing, and refuses what a deploy refuses.
Deploying or releasing to a removed channel brings it back. Each move is a
dev.flyerbase.hosting.v1.released event on FB_{P}_{E}_HOSTING, and each
removal a dev.flyerbase.hosting.v1.removed. Files go to the env bucket;
S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set for deploy, release,
rollback and diff.
With -url https://api.example.com, all but serve go through the environment's
own API and need neither NATS nor the bucket's keys. That is for CI: the job's
identity token gives it the rights that the Auth API's config lists for it. In
GitHub Actions the job needs only the permission id-token: write; elsewhere put
the token in $FLYERBASE_JOB_TOKEN or a file, -job-token-file. -auth-url is the
Auth API (default {-url}/auth), and -audience what the token is asked for in
GitHub (default fb-{project}-{env}).
Flags: -nats URL -project P -env E -replicas N -channel C -config FILE -no-release
       -dry-run -expires 7d|12h|30m|90s -addr HOST:PORT -site NAME -s3-endpoint URL -s3-bucket B -s3-region R -json
       -url URL -auth-url URL -job-token-file FILE -audience A`

// hostingCmd runs the hosting CLI. blobs replaces the S3 store in tests.
func hostingCmd(args []string, stdout io.Writer, blobs hosting.Blobs) error {
	fs := flag.NewFlagSet("hosting", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, hostingUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	replicas := fs.Int("replicas", 1, "hosting stream replicas, if this creates the stream")
	channel := fs.String("channel", "live", "channel deploy points at the release")
	configFile := fs.String("config", "", "site config or firebase.json for serve and deploy")
	var expires *string // nil without the flag
	fs.Func("expires", "how long after a deploy the preview ends, such as 7d, 12h, 30m or 90s", func(s string) error {
		expires = &s
		return nil
	})
	addr := fs.String("addr", "localhost:5000", "where serve listens")
	serveSite := fs.String("site", "", "which site serve takes from a config with several, by its site or target")
	noRelease := fs.Bool("no-release", false, "deploy uploads only and moves no channel")
	dryRun := fs.Bool("dry-run", false, "deploy only says what it would change, and changes nothing")
	s3Endpoint := fs.String("s3-endpoint", envOr("FLYERBASE_S3_ENDPOINT", "http://localhost:8333"), "S3-compatible endpoint")
	s3Bucket := fs.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	asJSON := fs.Bool("json", false, "print JSON")
	remote := addRemoteFlags(fs)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	ok := len(pos) > 0
	if ok {
		switch n := len(pos); pos[0] {
		case "deploy", "history", "remove":
			ok = n == 3
		case "release":
			ok = n == 4
		case "rollback", "diff":
			ok = n == 3 || n == 4
		case "channels", "serve":
			ok = n == 2
		default:
			ok = false
		}
	}
	if !ok {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	if pos[0] == "diff" && len(pos) == 4 && pos[3] == "" {
		return errors.New("the release is empty")
	}
	if *dryRun && pos[0] != "deploy" {
		return fmt.Errorf("-dry-run is for deploy, and %s takes none", pos[0])
	}
	if *serveSite != "" && pos[0] != "serve" {
		return fmt.Errorf("-site is for serve, and %s takes none", pos[0])
	}
	var lasts int64 // seconds, 0 without an end
	if expires != nil {
		switch {
		case pos[0] != "deploy":
			return fmt.Errorf("-expires is for deploy, and %s takes none", pos[0])
		case *noRelease:
			return errors.New("-expires gives a channel an end, and with -no-release the deploy moves none")
		case *channel == hosting.Live:
			return fmt.Errorf("-expires is for previews, use -channel: %w", hosting.ErrLive)
		}
		var err error
		if lasts, err = parseExpires(*expires); err != nil {
			return err
		}
		if _, err := endAfter(lasts); err != nil {
			return err
		}
	}
	if pos[0] == "serve" {
		return hostingServe(pos[1], *configFile, *serveSite, *addr, stdout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	api, err := remote.open(fs, *project, *env)
	if err != nil {
		return err
	}
	var he sites
	if api != nil {
		he = hosting.Remote{Client: *api}
	} else {
		store := storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *s3Bucket}
		if store.Bucket == "" {
			store.Bucket = fmt.Sprintf("fb-%s-%s", *project, *env)
		}
		direct, closeNATS, err := openHosting(ctx, *natsURL, hosting.Env{Blobs: blobs, Project: *project, Env: *env, Replicas: *replicas},
			store, pos[0], *dryRun)
		if err != nil {
			return err
		}
		defer closeNATS()
		he = direct
	}
	origin := event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/cli", *project, *env),
		AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal, Operator: operatorName()}
	site := pos[1]

	// end is the one that a deploy gave the channel, for when that moved nothing.
	printMove := func(p *hosting.Pointer, ch, release string, end time.Time) error {
		if p == nil {
			if *asJSON {
				out := map[string]any{"site": site, "channel": ch, "release": release}
				if !end.IsZero() {
					out["expires"] = end
				}
				return json.NewEncoder(stdout).Encode(out)
			}
			_, err := fmt.Fprintf(stdout, "%s/%s already serves release %s%s\n", site, ch, release, untilEnd(end))
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(p.Released)
		}
		_, err := fmt.Fprintf(stdout, "%s/%s now serves release %s (was %s, %d files)%s\n",
			site, ch, p.Release, orNone(p.PreviousRelease), p.Files, untilEnd(p.Expires))
		return err
	}

	switch pos[0] {
	case "deploy":
		var config *hosting.Config
		var ignore *hosting.Ignore
		if *configFile != "" {
			raw, err := os.ReadFile(*configFile)
			if err != nil {
				return err
			}
			if raw, err = hosting.ForSite(raw, site); err != nil {
				return err
			}
			if config, err = hosting.ParseConfig(raw); err != nil {
				return err
			}
			if ignore, err = hosting.ParseIgnore(raw); err != nil {
				return err
			}
		}
		m, local, ignored, err := hosting.ScanIgnoring(pos[2], ignore)
		if err != nil {
			return err
		}
		m.Config = config
		var changes *hosting.Changes
		if *dryRun { // before anything is printed, since it may be refused
			if changes, err = he.Compare(ctx, site, *channel, m); err != nil {
				return err
			}
			if _, err := endAfter(lasts); err != nil {
				return err
			}
		}
		if ignored > 0 {
			to := stdout
			if *asJSON {
				to = os.Stderr
			}
			_, _ = fmt.Fprintf(to, "left out by the config's ignore list: %d files\n", ignored)
		}
		if *dryRun {
			if *asJSON {
				return json.NewEncoder(stdout).Encode(changes)
			}
			return printChanges(stdout, changes)
		}
		id, n, err := he.Upload(ctx, site, m, local)
		if err != nil {
			return err
		}
		if !*asJSON {
			_, _ = fmt.Fprintf(stdout, "uploaded release %s: %d files, %d new\n", id, len(m.Files), n)
		}
		if *noRelease {
			if *asJSON {
				return json.NewEncoder(stdout).Encode(map[string]any{"site": site, "release": id, "files": len(m.Files), "uploaded": n})
			}
			return nil
		}
		end, err := endAfter(lasts)
		if err != nil {
			return err
		}
		p, err := he.ReleaseUntil(ctx, site, *channel, id, end, origin)
		if err != nil {
			return err
		}
		return printMove(p, *channel, id, end)
	case "release":
		p, err := he.Release(ctx, site, pos[2], pos[3], origin)
		if err != nil {
			return err
		}
		return printMove(p, pos[2], pos[3], time.Time{})
	case "rollback":
		to := ""
		if len(pos) == 4 {
			to = pos[3]
		}
		p, err := he.Rollback(ctx, site, pos[2], to, origin)
		if err != nil {
			return err
		}
		return printMove(p, pos[2], to, time.Time{})
	case "diff":
		to := ""
		if len(pos) == 4 {
			to = pos[3]
		}
		changes, err := he.CompareStored(ctx, site, pos[2], to)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(changes)
		}
		return printChanges(stdout, changes)
	case "remove":
		r, err := he.Remove(ctx, site, pos[2], origin)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(r)
		}
		_, err = fmt.Fprintf(stdout, "%s/%s is taken down (it served release %s)\n", site, r.Channel, r.PreviousRelease)
		return err
	case "channels":
		chs, err := he.Channels(ctx, site)
		if err != nil {
			return err
		}
		if *asJSON {
			out := make([]hosting.Released, len(chs))
			for i, c := range chs {
				out[i] = c.Released
			}
			return json.NewEncoder(stdout).Encode(out)
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "CHANNEL\tRELEASE\tFILES\tSINCE\tENDS")
		for _, c := range chs {
			ends := "never"
			if !c.Expires.IsZero() {
				ends = c.Expires.UTC().Format(time.RFC3339)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", c.Channel, c.Release, c.Files, c.Event.Time.Format(time.RFC3339), ends)
		}
		return tw.Flush()
	default: // history
		hist, err := he.History(ctx, site, pos[2])
		if err != nil {
			return err
		}
		if *asJSON {
			out := make([]any, len(hist))
			for i, h := range hist {
				if out[i] = h.Released; h.Removed {
					out[i] = hosting.Removed{Site: h.Site, Channel: h.Channel, PreviousRelease: h.PreviousRelease}
				}
			}
			return json.NewEncoder(stdout).Encode(out)
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "SEQ\tRELEASE\tTIME\tBY\tFILES")
		for _, h := range hist {
			by := h.Event.AuthID
			if h.RolledBackTo != "" {
				by += " (rollback)"
			}
			if h.Removed {
				h.Release = "(removed)"
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\n", h.Sequence, h.Release, h.Event.Time.Format(time.RFC3339), by, h.Files)
		}
		return tw.Flush()
	}
}

// openHosting is the environment's hosting itself, for a command that has access to NATS
// and the bucket.
func openHosting(ctx context.Context, natsURL string, he hosting.Env, store storage.S3Config, command string, dryRun bool) (*hosting.Env, func(), error) {
	if he.Blobs == nil {
		store.AccessKey, store.SecretKey = os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY")
		switch command {
		case "deploy", "release", "rollback", "diff":
			if store.AccessKey == "" || store.SecretKey == "" {
				return nil, nil, errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
			}
		}
		he.Blobs = storage.NewS3(store)
	}
	nc, err := natsconn.Connect(natsURL)
	if err != nil {
		return nil, nil, fmt.Errorf("nats: %w", err)
	}
	if he.JS, err = jetstream.New(nc); err != nil {
		nc.Close()
		return nil, nil, err
	}
	// remove has nothing to remove where there is no stream, and what only
	// compares makes none.
	if command != "remove" && command != "diff" && !dryRun {
		if err := he.Create(ctx); err != nil {
			nc.Close()
			return nil, nil, fmt.Errorf("hosting stream: %w", err)
		}
	}
	return &he, nc.Close, nil
}

// printChanges says what a deploy or a move to a stored release would change,
// for people.
func printChanges(w io.Writer, c *hosting.Changes) error {
	var b strings.Builder
	switch {
	case c.To != "":
		_, _ = fmt.Fprintf(&b, "%s/%s release %s compared with release %s:\n", c.Site, c.Channel, c.To, c.Release)
	case c.Release == "":
		_, _ = fmt.Fprintf(&b, "%s/%s serves nothing now:\n", c.Site, c.Channel)
	default:
		_, _ = fmt.Fprintf(&b, "%s/%s compared with release %s:\n", c.Site, c.Channel, c.Release)
	}
	for _, files := range []struct {
		what  string
		paths []string
	}{{"new", c.New}, {"changed", c.Changed}, {"gone", c.Gone}} {
		for _, p := range files.paths {
			_, _ = fmt.Fprintf(&b, "%s file: %s\n", files.what, onOneLine(p))
		}
	}
	if len(c.Rules) > 0 {
		_, _ = fmt.Fprintf(&b, "changed rules: %s\n", strings.Join(c.Rules, ", "))
	}
	if c.None() {
		_, _ = b.WriteString("nothing would change\n")
	}
	_, _ = fmt.Fprintf(&b, "unchanged files: %d\n", c.Unchanged)
	if c.To == "" {
		_, _ = b.WriteString("Nothing was deployed.\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// expiresPattern is what -expires takes.
var expiresPattern = regexp.MustCompile(`^([0-9]+)([dhms])$`)

// lastEnd is the last second of the year 9999, after which RFC 3339 has no
// time.
const lastEnd = 253402300799

// parseExpires is how many seconds -expires says.
func parseExpires(s string) (int64, error) {
	m := expiresPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("-expires %q: use a whole number and d, h, m or s, such as 7d, 12h, 30m or 90s", s)
	}
	unit := map[string]int64{"d": 24 * 60 * 60, "h": 60 * 60, "m": 60, "s": 1}[m[2]]
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > lastEnd/unit {
		return 0, fmt.Errorf("-expires %q is too long: a preview ends by the year 9999", s)
	}
	if n == 0 {
		return 0, fmt.Errorf("-expires %q: a preview lasts longer than nothing", s)
	}
	return n * unit, nil
}

// endAfter is the first whole second that is at least so many seconds from
// now, and the zero time for 0.
func endAfter(seconds int64) (time.Time, error) {
	if seconds == 0 {
		return time.Time{}, nil
	}
	now := time.Now()
	end := now.Unix() + seconds
	if now.Nanosecond() > 0 {
		end++
	}
	if end > lastEnd {
		return time.Time{}, errors.New("-expires is too long: a preview ends by the year 9999")
	}
	return time.Unix(end, 0).UTC(), nil
}

// untilEnd says when a channel ends, and nothing if it doesn't.
func untilEnd(end time.Time) string {
	if end.IsZero() {
		return ""
	}
	return " until " + end.UTC().Format(time.RFC3339)
}
