// Command regiondrill is the part of hack/region-drill.sh that writes, and
// that looks afterwards at what came back. It keeps its own record of every
// acknowledged write in a file outside of the cluster, so that what was lost
// is measured and not assumed.
//
//	seed     make people, documents, files and a task
//	between  write more, once the files were copied off site
//	copied   wait until the documents and the rest are in the archive
//	late     write more, once all was copied: this is what a loss costs
//	copy     mirror a part of the bucket from one store to another
//	verify   after the recovery, compare all of it with the record
//	serve    take tasks, as a function would, and list them at GET /got
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/statebackup"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

// The names of the phases a write can belong to, in order.
const (
	phaseSeed    = "seed"    // in every copy
	phaseBetween = "between" // in the copy of the documents, not in that of the files
	phaseLate    = "late"    // in no copy
)

// taskID is the task that waits through the loss, and queue where.
const taskID, queue = "region-task", "region"

// ledger is the record.
type ledger struct {
	Owner    person             `json:"owner"`
	Other    person             `json:"other"`
	Approver person             `json:"approver"` // may read everybody's events
	Blocked  person             `json:"blocked"`  // disabled in the seed
	Docs     map[string][]write `json:"docs"`     // by ID, in the order written
	Files    map[string][]write `json:"files"`    // by name
}

type person struct {
	UID     string `json:"uid"`
	Refresh string `json:"refresh"`
}

// write is one acknowledged write of a document or a file.
type write struct {
	Phase   string    `json:"phase"`
	At      time.Time `json:"at"`
	Deleted bool      `json:"deleted,omitempty"`
	Version uint64    `json:"version,omitempty"` // of a document
	Title   string    `json:"title,omitempty"`
	File    string    `json:"file,omitempty"` // that the document names
	Sum     string    `json:"sum,omitempty"`  // of a file's content
}

type drill struct {
	authURL, dataURL, storageURL, natsURL, s3, bucket, project, env, cli, path, sink string

	l      ledger
	tokens map[string]string
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "regiondrill:", err)
		os.Exit(1)
	}
}

func run() error {
	d := &drill{tokens: map[string]string{}}
	flag.StringVar(&d.authURL, "auth", "http://127.0.0.1:18090", "Auth API")
	flag.StringVar(&d.dataURL, "data", "http://127.0.0.1:18091", "Data API")
	flag.StringVar(&d.storageURL, "storage", "http://127.0.0.1:18092", "Storage API")
	flag.StringVar(&d.natsURL, "nats", nats.DefaultURL, "NATS URL")
	flag.StringVar(&d.s3, "s3", "http://127.0.0.1:18333", "the store")
	flag.StringVar(&d.bucket, "bucket", "e2e", "bucket in the store")
	flag.StringVar(&d.project, "project", "demo", "project")
	flag.StringVar(&d.env, "env", "dev", "environment")
	flag.StringVar(&d.cli, "cli", "flyerbase", "the flyerbase command")
	flag.StringVar(&d.path, "ledger", "ledger.json", "the record of what was written")
	flag.StringVar(&d.sink, "sink", "", "verify: the address of regiondrill serve")
	to := flag.String("to", "", "copy: the store to copy to")
	addr := flag.String("addr", ":8080", "serve: listen address")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	switch flag.Arg(0) {
	case "copy":
		return mirror(ctx, d.store(d.s3), d.store(*to), flag.Args()[1:])
	case "serve":
		return serve(*addr)
	case "seed":
		d.l = ledger{Docs: map[string][]write{}, Files: map[string][]write{}}
		return errors.Join(d.seed(ctx), d.save())
	}
	b, err := os.ReadFile(d.path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &d.l); err != nil {
		return err
	}
	switch flag.Arg(0) {
	case phaseBetween:
		return errors.Join(d.between(ctx), d.save())
	case "copied":
		return d.copied(ctx)
	case phaseLate:
		return errors.Join(d.late(ctx), d.save())
	case "verify":
		return errors.Join(d.verify(ctx), d.save())
	}
	return errors.New("the command is seed, between, copied, late, copy, verify or serve")
}

func (d *drill) save() error {
	b, err := json.MarshalIndent(d.l, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(d.path, b, 0o600)
}

func (d *drill) store(endpoint string) *storage.S3 {
	return storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: d.bucket,
		AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})
}

// seed writes what every copy will have.
func (d *drill) seed(ctx context.Context) error {
	for _, p := range []*person{&d.l.Owner, &d.l.Other, &d.l.Approver, &d.l.Blocked} {
		var out struct {
			UID     string `json:"uid"`
			Refresh string `json:"refresh_token"`
		}
		if code, err := call(ctx, http.MethodPost, d.authURL+"/v1/accounts:signInAnonymously", "", nil, nil, &out); err != nil || code != http.StatusOK {
			return refused("sign in", code, err)
		}
		*p = person{out.UID, out.Refresh}
	}
	if err := errors.Join(d.flyerbase(ctx, "users", "roles", d.l.Approver.UID, "approver"),
		d.flyerbase(ctx, "users", "disable", d.l.Blocked.UID)); err != nil {
		return err
	}
	for i := range 10 {
		if err := d.pair(ctx, phaseSeed, fmt.Sprintf("region-%d", i)); err != nil {
			return err
		}
	}
	for range 5 {
		if err := d.update(ctx, phaseSeed, "region-1"); err != nil {
			return err
		}
	}
	if err := d.removePair(ctx, phaseSeed, "region-0"); err != nil {
		return err
	}
	js, done, err := d.jetstream()
	if err != nil {
		return err
	}
	defer done()
	q := tasks.Env{JS: js, Project: d.project, Env: d.env}
	_, err = q.Enqueue(ctx, queue, tasks.Task{ID: taskID, Data: "events/region-1"},
		event.Origin{Source: "//flyerbase/drill", AuthType: event.AuthSystem, AuthID: "drill"})
	return err
}

// between writes what makes the two copies differ, in each way there is.
func (d *drill) between(ctx context.Context) error {
	for i := range 3 {
		if err := d.pair(ctx, phaseBetween, fmt.Sprintf("between-%d", i)); err != nil {
			return err
		}
	}
	return errors.Join(d.update(ctx, phaseBetween, "region-2"), d.removePair(ctx, phaseBetween, "region-3"),
		d.upload(ctx, phaseBetween, d.file("region-4")))
}

// late writes what no copy has, and takes a role away.
func (d *drill) late(ctx context.Context) error {
	for i := range 3 {
		if err := d.pair(ctx, phaseLate, fmt.Sprintf("late-%d", i)); err != nil {
			return err
		}
	}
	return errors.Join(d.update(ctx, phaseLate, "region-5"), d.removePair(ctx, phaseLate, "region-6"),
		d.flyerbase(ctx, "users", "roles", "-none", d.l.Approver.UID))
}

func (d *drill) file(id string) string { return "flyers/" + d.l.Owner.UID + "/" + id + ".png" }

func fileURL(d *drill, name string) string {
	return d.storageURL + "/v1/buckets/" + d.bucket + "/objects/" + name
}

func (d *drill) docURL(id string) string { return d.dataURL + "/v1/documents/events/" + id }

// pair writes a file and a document that names it.
func (d *drill) pair(ctx context.Context, phase, id string) error {
	name := d.file(id)
	if err := d.upload(ctx, phase, name); err != nil {
		return err
	}
	return d.write(ctx, phase, id, http.MethodPost, "", map[string]any{"owner": d.l.Owner.UID, "status": "pending", "title": id, "description": name})
}

func (d *drill) update(ctx context.Context, phase, id string) error {
	return d.write(ctx, phase, id, http.MethodPatch, "?updateMask=title", map[string]any{"title": id + " " + rand.Text()})
}

func (d *drill) write(ctx context.Context, phase, id, method, query string, body map[string]any) error {
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	var out struct {
		Version uint64 `json:"version"`
	}
	if code, err := call(ctx, method, d.docURL(id)+query, token, nil, body, &out); err != nil || code >= 300 || out.Version == 0 {
		return refused(method+" events/"+id, code, err)
	}
	d.l.Docs[id] = append(d.l.Docs[id], write{Phase: phase, At: time.Now().UTC(), Version: out.Version, Title: fmt.Sprint(body["title"]), File: d.file(id)})
	return nil
}

func (d *drill) upload(ctx context.Context, phase, name string) error {
	content := make([]byte, 4096)
	_, _ = rand.Read(content)
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	if code, err := call(ctx, http.MethodPut, fileURL(d, name), token, http.Header{"Content-Type": {"image/png"}}, content, nil); err != nil || code >= 300 {
		return refused(fmt.Sprintf("upload %s", name), code, err)
	}
	d.l.Files[name] = append(d.l.Files[name], write{Phase: phase, At: time.Now().UTC(), Sum: sum(content)})
	return nil
}

func (d *drill) removePair(ctx context.Context, phase, id string) error {
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	if code, err := call(ctx, http.MethodDelete, d.docURL(id), token, nil, nil, nil); err != nil || code >= 300 {
		return refused(fmt.Sprintf("delete events/%s", id), code, err)
	}
	d.l.Docs[id] = append(d.l.Docs[id], write{Phase: phase, At: time.Now().UTC(), Deleted: true})
	return d.removeFile(ctx, phase, d.file(id))
}

func (d *drill) removeFile(ctx context.Context, phase, name string) error {
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	if code, err := call(ctx, http.MethodDelete, fileURL(d, name), token, nil, nil, nil); err != nil || code >= 300 {
		return refused(fmt.Sprintf("delete %s", name), code, err)
	}
	d.l.Files[name] = append(d.l.Files[name], write{Phase: phase, At: time.Now().UTC(), Deleted: true})
	return nil
}

func (d *drill) jetstream() (jetstream.JetStream, func(), error) {
	nc, err := natsconn.Connect(d.natsURL)
	if err != nil {
		return nil, nil, err
	}
	js, err := jetstream.New(nc)
	return js, nc.Close, err
}

// copied waits until the archiver has copied, by itself, all there is.
func (d *drill) copied(ctx context.Context) error {
	js, done, err := d.jetstream()
	if err != nil {
		return err
	}
	defer done()
	scope := subject.Scope{Project: d.project, Env: d.env, Database: "default"}
	want := map[string]uint64{}
	for _, name := range []string{scope.Stream(), subject.EnvStream(d.project, d.env, "AUTH"), subject.EnvStream(d.project, d.env, "STORAGE"), subject.EnvStream(d.project, d.env, "TASKS")} {
		s, err := js.Stream(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		want[name] = s.CachedInfo().State.LastSeq
	}
	st := d.store(d.s3)
	log := archive.Restore{JS: js, Scope: scope, Store: st, Prefix: "log"}
	for {
		have := map[string]uint64{}
		if p, err := log.Plan(ctx); err == nil {
			have[p.Stream] = p.LastArchived
		}
		ms, err := (statebackup.Env{JS: js, Project: d.project, Env: d.env, Store: st}).Latest(ctx, time.Time{})
		if err != nil {
			return err
		}
		for _, m := range ms {
			have[m.Stream] = m.Seen.Last
		}
		behind := false
		for name, seq := range want {
			behind = behind || have[name] < seq
		}
		if !behind {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the copies are at %v, want %v", have, want)
		case <-time.After(time.Second):
		}
	}
}

// verify compares what the restored environment has with the record.
func (d *drill) verify(ctx context.Context) error {
	reported, err := d.reported(ctx)
	if err != nil {
		return err
	}
	return errors.Join(d.documents(ctx, reported), d.access(ctx), d.task(ctx), d.repair(ctx, reported))
}

// reported is what flyerbase storage check says of the files, by name.
func (d *drill) reported(ctx context.Context) (map[string]string, error) {
	cmd := exec.CommandContext(ctx, d.cli, "storage", "check", "-json", "-project", d.project, "-env", d.env, //nolint:gosec // the drill's own command
		"-nats", d.natsURL, "-s3-endpoint", d.s3, "-s3-bucket", d.bucket, d.bucket)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var counts storage.CheckReport
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &counts); err != nil {
		return nil, fmt.Errorf("flyerbase storage check said %q", out)
	}
	if (exit != nil) != (counts.Lost() > 0) {
		return nil, fmt.Errorf("flyerbase storage check ended with %w and %+v", err, counts)
	}
	got := map[string]string{}
	for _, l := range lines[:len(lines)-1] {
		var f storage.CheckedFile
		if err := json.Unmarshal([]byte(l), &f); err != nil {
			return nil, err
		}
		if f.Recorded == nil && f.Written == nil {
			return nil, fmt.Errorf("no time in %s", l)
		}
		got[f.Name] = f.Outcome
	}
	return got, nil
}

// documents checks each document, and the file that it names.
func (d *drill) documents(ctx context.Context, reported map[string]string) error {
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	var errs []error
	var lost []write
	acked, dangling := 0, 0
	st := d.store(d.s3)
	for _, id := range slices.Sorted(maps.Keys(d.l.Docs)) {
		ws := d.l.Docs[id]
		acked += len(ws)
		late := slices.IndexFunc(ws, func(w write) bool { return w.Phase == phaseLate })
		if late < 0 {
			late = len(ws)
		}
		var got struct {
			Version uint64 `json:"version"`
			Data    struct {
				Title       string `json:"title"`
				Description string `json:"description"`
			} `json:"data"`
		}
		code, err := call(ctx, http.MethodGet, d.docURL(id)+"?minVersion="+strconv.FormatUint(latest(ws[:late]).Version, 10), token, nil, nil, &got)
		if err != nil {
			return err
		}
		// The document has to be as one of its writes left it: the last one
		// that was copied, or a later one. More than that is lost.
		at := -1
		for i := len(ws) - 1; i >= max(late-1, 0) && at < 0; i-- {
			if ws[i].Deleted && gone(code) || !ws[i].Deleted && code == http.StatusOK && got.Version == ws[i].Version && got.Data.Title == ws[i].Title {
				at = i
			}
		}
		if at < 0 && (late > 0 || !gone(code)) {
			errs = append(errs, fmt.Errorf("events/%s is not as any acknowledged write left it: HTTP %d, %+v, want %+v", id, code, got, latest(ws[:late])))
			continue
		}
		lost = append(lost, ws[at+1:]...)
		if code != http.StatusOK {
			continue
		}
		// What it names has to be there with the content it had, or be reported.
		content, err := st.Get(ctx, d.bucket+"/"+got.Data.Description)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		fs := d.l.Files[got.Data.Description]
		if last := latest(slices.DeleteFunc(slices.Clone(fs), func(w write) bool { return w.Phase == phaseLate })); err != nil || sum(content) != last.Sum {
			dangling++
			if reported[got.Data.Description] == "" {
				errs = append(errs, fmt.Errorf("events/%s names a file that isn't as it was, and nothing says so", id))
			}
		}
	}
	if dangling == 0 {
		errs = append(errs, errors.New("no document names a file that is lost, so this drill proves nothing"))
	}
	from, to := time.Time{}, time.Time{}
	for _, w := range lost {
		if from.IsZero() || w.At.Before(from) {
			from = w.At
		}
		if w.At.After(to) {
			to = w.At
		}
	}
	fmt.Printf("documents: %d of %d acknowledged writes are lost, the first of them %.1f s before the last; %d documents name a file that is lost or older, and each is reported\n",
		len(lost), acked, to.Sub(from).Seconds(), dangling)
	want := map[string]string{}
	for i := range 3 {
		want[d.file(fmt.Sprintf("between-%d", i))] = storage.FileMissing
	}
	want[d.file("region-3")], want[d.file("region-4")] = storage.FileReturned, storage.FileOlder
	if !maps.Equal(reported, want) {
		errs = append(errs, fmt.Errorf("flyerbase storage check found %v, want %v", reported, want))
	}
	return errors.Join(errs...)
}

// access checks who may read, with the tokens and roles from before the loss.
func (d *drill) access(ctx context.Context) error {
	var errs []error
	for _, c := range []struct {
		who  string
		p    person
		doc  bool
		file bool
	}{{"the owner", d.l.Owner, true, true}, {"somebody else", d.l.Other, false, false}, {"the approver", d.l.Approver, true, false}} {
		token, err := d.token(ctx, c.p)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.who, err))
			continue
		}
		for u, want := range map[string]bool{d.docURL("region-1"): c.doc, fileURL(d, d.file("region-1")) + "?alt=url": c.file} {
			code, err := call(ctx, http.MethodGet, u, token, nil, nil, nil)
			if err != nil || (code == http.StatusOK) != want || (!want && code != http.StatusForbidden) {
				errs = append(errs, refused(fmt.Sprintf("%s reads %s, allowed: %v", c.who, u, want), code, err))
			}
		}
	}
	if _, err := d.token(ctx, d.l.Blocked); err == nil {
		errs = append(errs, errors.New("an account that was disabled before the copy can sign in"))
	}
	if len(errs) == 0 {
		fmt.Println("access: people sign in with what they had, read what they could, and nobody else's; a disabled account is refused; a role taken away in the last seconds is back")
	}
	return errors.Join(errs...)
}

// task waits for the task from before the loss, and for what it names.
func (d *drill) task(ctx context.Context) error {
	for range 60 {
		var got []string
		if code, err := call(ctx, http.MethodGet, d.sink+"/got", "", nil, nil, &got); err == nil && code == http.StatusOK && slices.ContainsFunc(got, func(b string) bool { return b == taskID+` "events/region-1"` }) {
			fmt.Println("tasks: the one that waited was delivered")
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return errors.New("the task that waited wasn't delivered within two minutes")
}

// repair writes again, and mends the files as the runbook says.
func (d *drill) repair(ctx context.Context, reported map[string]string) error {
	token, err := d.token(ctx, d.l.Owner)
	if err != nil {
		return err
	}
	kept := latest(d.l.Docs["region-2"])
	if code, err := call(ctx, http.MethodPatch, d.docURL("region-2")+"?updateMask=title", token,
		http.Header{"If-Match": {strconv.FormatUint(kept.Version, 10)}}, map[string]any{"title": "after"}, nil); err != nil || code != http.StatusOK {
		return refused("an update of the restored version", code, err)
	}
	if code, err := call(ctx, http.MethodPost, d.docURL("region-1"), token, nil, map[string]any{"owner": d.l.Owner.UID, "status": "pending", "title": "again"}, nil); err != nil || code != http.StatusConflict {
		return refused("a create over a restored document, which wants 409", code, err)
	}
	for name, outcome := range reported {
		if outcome == storage.FileReturned {
			err = d.removeFile(ctx, "after", name)
		} else {
			err = d.upload(ctx, "after", name)
		}
		if err != nil {
			return err
		}
	}
	left, err := d.reported(ctx)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("after the repair these files still differ: %v", left)
	}
	fmt.Println("writes: work on the restored versions, and once the files are mended nothing differs any more")
	return nil
}

func latest(ws []write) write {
	if len(ws) == 0 {
		return write{Deleted: true}
	}
	return ws[len(ws)-1]
}

// refused is a request that didn't end as it should.
func refused(what string, code int, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: HTTP %d", what, code)
}

func gone(code int) bool { return code == http.StatusNotFound }

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (d *drill) token(ctx context.Context, p person) (string, error) {
	if t := d.tokens[p.UID]; t != "" {
		return t, nil
	}
	body := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {p.Refresh}}.Encode()
	var out struct {
		Token string `json:"access_token"`
	}
	code, err := call(ctx, http.MethodPost, d.authURL+"/v1/token", "", http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, []byte(body), &out)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK || out.Token == "" {
		return "", fmt.Errorf("a refresh token was refused: HTTP %d", code)
	}
	d.tokens[p.UID] = out.Token
	return out.Token, nil
}

// call sends one request, with a body as JSON unless it is bytes, and reads the answer.
func call(ctx context.Context, method, addr, token string, header http.Header, body, into any) (int, error) {
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	default:
		j, err := json.Marshal(b)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(j)
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, addr, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	maps.Copy(req.Header, header)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil || into == nil || resp.StatusCode >= 300 {
		return resp.StatusCode, err
	}
	return resp.StatusCode, json.Unmarshal(out, into)
}

func (d *drill) flyerbase(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, d.cli, args...) //nolint:gosec // the drill's own command
	cmd.Env = append(os.Environ(), "FLYERBASE_NATS_URL="+d.natsURL)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("flyerbase %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

// mirror makes the objects under each prefix in to what they are in from, as a
// store's own replication does: with what is stored beside the content.
func mirror(ctx context.Context, from, to *storage.S3, prefixes []string) error {
	if err := to.EnsureBucket(ctx); err != nil {
		return err
	}
	copied, removed := 0, 0
	for _, prefix := range prefixes {
		keys, err := from.List(ctx, prefix)
		if err != nil {
			return err
		}
		had, err := to.List(ctx, prefix)
		if err != nil {
			return err
		}
		for _, k := range keys {
			info, err := from.Stat(ctx, k)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			if there, err := to.Stat(ctx, k); err == nil && there.ETag == info.ETag && there.Generation == info.Generation {
				continue
			}
			b, err := from.Get(ctx, k)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			if err := to.PutGeneration(ctx, k, bytes.NewReader(b), int64(len(b)), info.ContentType, info.Generation); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			copied++
		}
		for _, k := range had {
			if !slices.Contains(keys, k) {
				if err := to.Delete(ctx, k); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				removed++
			}
		}
	}
	fmt.Printf("copied %d objects of %s, removed %d\n", copied, strings.Join(prefixes, ", "), removed)
	return nil
}

// serve is the function that tasks go to.
func serve(addr string) error {
	var mu sync.Mutex
	got := []string{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /got", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(got)
	})
	mux.HandleFunc("POST /", func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Header.Get("Ce-Id")+" "+string(b))
	})
	return (&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe()
}
