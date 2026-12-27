package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
  remove <site> <channel>            take a preview channel down, never live
  channels <site>                    list channels and the release each serves
  history <site> <channel>           list a channel's kept moves and removals, oldest first

serve and deploy read -config, a site config or a whole firebase.json, for
redirects, rewrites and headers. serve listens on -addr (localhost:5000) and
needs no NATS and no bucket; what changes in dir shows on the next reload.
For deploy, use -channel pr-12 for a preview, and -no-release to upload only.
Deploying or releasing to a removed channel brings it back. Each move is a
dev.flyerbase.hosting.v1.released event on FB_{P}_{E}_HOSTING, and each
removal a dev.flyerbase.hosting.v1.removed. Files go to the env bucket;
S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set for deploy, release and
rollback.
Flags: -nats URL -project P -env E -replicas N -channel C -config FILE -no-release
       -addr HOST:PORT -s3-endpoint URL -s3-bucket B -s3-region R -json`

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
	addr := fs.String("addr", "localhost:5000", "where serve listens")
	noRelease := fs.Bool("no-release", false, "deploy uploads only and moves no channel")
	s3Endpoint := fs.String("s3-endpoint", envOr("FLYERBASE_S3_ENDPOINT", "http://localhost:8333"), "S3-compatible endpoint")
	s3Bucket := fs.String("s3-bucket", "", "physical bucket (default fb-{project}-{env})")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	asJSON := fs.Bool("json", false, "print JSON")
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
		case "rollback":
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
	if pos[0] == "serve" {
		return hostingServe(pos[1], *configFile, *addr, stdout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	if blobs == nil {
		key, secret := os.Getenv("S3_ACCESS_KEY_ID"), os.Getenv("S3_SECRET_ACCESS_KEY")
		switch pos[0] {
		case "deploy", "release", "rollback":
			if key == "" || secret == "" {
				return errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
			}
		}
		if *s3Bucket == "" {
			*s3Bucket = fmt.Sprintf("fb-%s-%s", *project, *env)
		}
		blobs = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: *s3Bucket,
			AccessKey: key, SecretKey: secret})
	}
	he := hosting.Env{JS: js, Blobs: blobs, Project: *project, Env: *env, Replicas: *replicas}
	if pos[0] != "remove" { // which has nothing to remove where there is no stream
		if err := he.Create(ctx); err != nil {
			return fmt.Errorf("hosting stream: %w", err)
		}
	}
	origin := event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/cli", *project, *env),
		AuthType: event.AuthSystem, AuthID: "flyerbase-cli", Sensitivity: event.Internal}
	site := pos[1]

	printMove := func(p *hosting.Pointer, ch, release string) error {
		if p == nil {
			if *asJSON {
				return json.NewEncoder(stdout).Encode(map[string]string{"site": site, "channel": ch, "release": release})
			}
			_, err := fmt.Fprintf(stdout, "%s/%s already serves release %s\n", site, ch, release)
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(p.Released)
		}
		_, err := fmt.Fprintf(stdout, "%s/%s now serves release %s (was %s, %d files)\n",
			site, ch, p.Release, orNone(p.PreviousRelease), p.Files)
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
		if ignored > 0 {
			to := stdout
			if *asJSON {
				to = os.Stderr
			}
			_, _ = fmt.Fprintf(to, "left out by the config's ignore list: %d files\n", ignored)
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
		p, err := he.Release(ctx, site, *channel, id, origin)
		if err != nil {
			return err
		}
		return printMove(p, *channel, id)
	case "release":
		p, err := he.Release(ctx, site, pos[2], pos[3], origin)
		if err != nil {
			return err
		}
		return printMove(p, pos[2], pos[3])
	case "rollback":
		to := ""
		if len(pos) == 4 {
			to = pos[3]
		}
		p, err := he.Rollback(ctx, site, pos[2], to, origin)
		if err != nil {
			return err
		}
		return printMove(p, pos[2], to)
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
		_, _ = fmt.Fprintln(tw, "CHANNEL\tRELEASE\tFILES\tSINCE")
		for _, c := range chs {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", c.Channel, c.Release, c.Files, c.Event.Time.Format(time.RFC3339))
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
