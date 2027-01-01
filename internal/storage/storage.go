// Package storage is the Storage API: authorized uploads to an
// S3-compatible store, an object.v1.finalized event on the log for each one,
// and signed download URLs.
//
// Rules see each object as a StorageObject whose id is its path, inside a
// chain of Folder entities, one per path prefix. Paths under an owner folder
// (users/{uid}/... by default) carry owner = User::{uid}, which is how the
// Firebase pattern match /users/{uid}/{allPaths=**} becomes Cedar.
package storage

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash for integrity, not security
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var tracer = otel.Tracer("github.com/ns-consult/flyerbase/internal/storage")

// Errors the HTTP layer maps to status codes.
var (
	ErrNotFound         = errors.New("not found")
	ErrDenied           = errors.New("permission denied")
	ErrBadInput         = errors.New("bad request")
	ErrTooLarge         = errors.New("object too large")
	ErrMoveDeleteFailed = errors.New("copied object, but deleting the original failed: both files remain")
)

// Authorizer is the rules engine, in process or over HTTP.
type Authorizer interface {
	Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error)
}

// API serves objects for one project env.
type API struct {
	Blobs   Blobs
	Rules   Authorizer
	Auth    caller.Authenticator
	JS      jetstream.JetStream
	Project string
	Env     string
	// Source is the CloudEvents source of events this API writes.
	Source string
	// Operator runs a command that uses this API, for the events it writes.
	Operator string
	// MaxSize is a hard cap before rules run. Default 32 MiB.
	MaxSize int64
	// OwnerFolders are top-level folders whose second segment is the owning
	// user's id. Default ["users"].
	OwnerFolders []string
	// Paths name parts of a file's path for the rules, in context.params.
	Paths []Path
	// Firebase are the match paths and conditions of an imported storage.rules file. With
	// them the rules are asked about get, list, create and delete.
	Firebase *storagerules.Matcher
	// Now is the clock for request.time in those rules. Default time.Now.
	Now func() time.Time
	// URLTTL is how long signed URLs live. Default 15 minutes.
	URLTTL time.Duration
	// ListTime is how long List looks for files before it ends its page with
	// what it has, even if that is nothing. 0 is no limit.
	ListTime time.Duration
	// PageKey seals the tokens of pages that ended so, since such a token says
	// how far List got, which may be a file that the caller can't know of. All
	// instances need the same one. The tokens of download links come from it too.
	// Default a random key of this process.
	PageKey []byte
	// FirebaseBuckets are the buckets that Firebase's own SDK may read, by the names
	// that the SDK has for them. Without any there are no routes for it.
	FirebaseBuckets map[string]string
}

// Object describes a stored object.
type Object struct {
	Bucket      string `json:"bucket"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	MD5Hash     string `json:"md5Hash,omitempty"`
	EventID     string `json:"eventId,omitempty"`
	Sequence    uint64 `json:"sequence,omitempty"`
	Revision    string `json:"rulesetRevision,omitempty"`
	// Generation is the id of the event that made the object known.
	Generation string `json:"generation,omitempty"`
	// Registered is true when Register registered the object just now.
	Registered bool `json:"registered,omitempty"`
}

// StreamConfig is the stream for storage events in one project env.
func StreamConfig(project, env string, replicas int) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:       subject.EnvStream(project, env, "STORAGE"),
		Subjects:   []string{fmt.Sprintf("%s.%s.%s.bucket.>", subject.Root, project, env)},
		Storage:    jetstream.FileStorage,
		Replicas:   replicas,
		Duplicates: 2 * time.Minute,
	}
}

// Ensure creates or updates the storage event stream.
func (a *API) Ensure(ctx context.Context, replicas int) error {
	_, err := a.JS.CreateOrUpdateStream(ctx, StreamConfig(a.Project, a.Env, replicas))
	return err
}

// Upload authorizes, stores, and announces one object. The event is appended
// only after the bytes are stored, so a consumer can always read what an
// event names.
func (a *API) Upload(ctx context.Context, p caller.Principal, bucket, name string, body io.Reader, size int64, contentType string) (_ Object, err error) {
	ctx, span := tracer.Start(ctx, "storage.upload")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.object", name),
		attribute.Int64("flyerbase.size", size))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	natsSubj, err := a.check(bucket, name)
	if err != nil {
		return Object{}, err
	}
	if size < 0 {
		return Object{}, fmt.Errorf("%w: Content-Length is required", ErrBadInput)
	}
	if size > a.maxSize() {
		return Object{}, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, a.maxSize())
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	dec, taken, err := a.authorizeNew(ctx, p, bucket, name, size, contentType)
	if err != nil {
		return Object{}, err
	}

	if taken && IsOnlyNew(ctx) {
		return Object{}, ErrTaken
	}

	// The event is made first so its id, the object's generation, can be
	// stored with the bytes; its data is filled in once the MD5 is known.
	ev, err := a.newObjectEvent(ctx, p, event.ObjectFinalized, bucket, name, dec.Revision)
	if err != nil {
		return Object{}, err
	}
	// All of it first: if somebody else takes the name meanwhile, it goes out once more.
	whole, err := io.ReadAll(io.LimitReader(body, size))
	if err != nil {
		return Object{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if int64(len(whole)) != size {
		return Object{}, fmt.Errorf("%w: body was %d bytes, Content-Length %d", ErrBadInput, len(whole), size)
	}
	put := func(ctx context.Context) error {
		if reg, ok := a.Blobs.(Registry); ok {
			return reg.PutGeneration(ctx, key(bucket, name), bytes.NewReader(whole), size, contentType, ev.ID)
		}
		return a.Blobs.Put(ctx, key(bucket, name), bytes.NewReader(whole), size, contentType)
	}
	if dec, err = a.write(ctx, p, bucket, name, size, contentType, dec, taken, put); err != nil {
		return Object{}, err
	}
	ev.RulesetRevision = dec.Revision
	h := md5.Sum(whole) //nolint:gosec // see import

	obj := Object{Bucket: bucket, Name: name, Size: size, ContentType: contentType,
		MD5Hash: base64.StdEncoding.EncodeToString(h[:]), Revision: dec.Revision}
	seq, err := a.publish(ctx, natsSubj, ev, event.ObjectData{Bucket: bucket, Name: name, Size: size,
		ContentType: contentType, MD5Hash: obj.MD5Hash, Generation: ev.ID})
	if err != nil {
		return Object{}, err
	}
	obj.EventID, obj.Sequence, obj.Generation = ev.ID, seq, ev.ID
	return obj, nil
}

// newObjectEvent makes an object.v1.* event (typ) for an object, without
// data.
func (a *API) newObjectEvent(ctx context.Context, p caller.Principal, typ, bucket, name, revision string) (*event.Event, error) {
	ev, err := event.New(typ, "buckets/"+bucket+"/objects/"+name, event.Origin{
		Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: telemetry.TraceParent(ctx),
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal,
		Operator: a.Operator,
	}, nil)
	if err != nil {
		return nil, err
	}
	ev.RulesetRevision = revision
	ev.PartitionKey = bucket + "/" + name
	return ev, nil
}

// publish sets the event's data and appends it, returning its sequence.
func (a *API) publish(ctx context.Context, natsSubj string, ev *event.Event, data event.ObjectData) (uint64, error) {
	ev.Data, _ = json.Marshal(data)
	if err := ev.Validate(); err != nil {
		return 0, err
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	ack, err := a.JS.Publish(ctx, natsSubj, raw, jetstream.WithMsgID(ev.ID))
	if err != nil {
		return 0, fmt.Errorf("append: %w", err)
	}
	return ack.Sequence, nil
}

// Delete removes an object and appends object.v1.deleted with what the
// object was (size, type, MD5, and the generation that was deleted). The
// caller needs deleteObject, checked against the stored object. The event
// is appended before the bytes go: a crash in between leaves the object,
// and the retry deletes it and appends the event again, so a trigger sees
// the delete at least once.
func (a *API) Delete(ctx context.Context, p caller.Principal, bucket, name string) (_ Object, err error) {
	ctx, span := tracer.Start(ctx, "storage.delete")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.object", name))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	natsSubj, err := a.check(bucket, name)
	if err != nil {
		return Object{}, err
	}
	del, ok := a.Blobs.(Deleter)
	if !ok {
		return Object{}, fmt.Errorf("%w: this store cannot delete objects", ErrBadInput)
	}
	var info Info
	if reg, ok := a.Blobs.(Registry); ok {
		info, err = reg.Stat(ctx, key(bucket, name))
	} else {
		info.Size, info.ContentType, err = a.Blobs.Head(ctx, key(bucket, name))
	}
	if errors.Is(err, ErrNotFound) {
		guess := mime.TypeByExtension(path.Ext(name))
		if guess == "" {
			guess = "application/octet-stream"
		}
		if _, derr := a.authorizeDelete(ctx, p, bucket, name, 0, guess, false); derr != nil {
			return Object{}, derr
		}
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	ctype := info.ContentType
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	dec, err := a.authorizeDelete(ctx, p, bucket, name, info.Size, ctype, true)
	if err != nil {
		return Object{}, err
	}
	ev, err := a.newObjectEvent(ctx, p, event.ObjectDeleted, bucket, name, dec.Revision)
	if err != nil {
		return Object{}, err
	}
	seq, err := a.publish(ctx, natsSubj, ev, event.ObjectData{Bucket: bucket, Name: name, Size: info.Size,
		ContentType: ctype, MD5Hash: info.MD5Hash, Generation: info.Generation})
	if err != nil {
		return Object{}, err
	}
	if err := del.Delete(ctx, key(bucket, name)); err != nil {
		return Object{}, fmt.Errorf("store: %w", err)
	}
	return Object{Bucket: bucket, Name: name, Size: info.Size, ContentType: ctype, MD5Hash: info.MD5Hash,
		Generation: info.Generation, EventID: ev.ID, Sequence: seq, Revision: dec.Revision}, nil
}

// RegisterOptions are the options of Register.
type RegisterOptions struct {
	// NoEvent registers the object without appending object.v1.finalized,
	// for buckets whose triggers should not run on old objects.
	NoEvent bool `json:"noEvent,omitempty"`
	// TimeCreated is the object's original creation time, RFC 3339, kept
	// in the event data.
	TimeCreated string `json:"timeCreated,omitempty"`
	// dryRun checks everything and changes nothing: Registered says then
	// that the object would be.
	dryRun bool
}

// Register makes an object that was copied into the store directly (by
// Storage Transfer Service or rclone) known as if it had been uploaded: it
// authorizes writeObject against the stored size and type, appends
// object.v1.finalized (unless NoEvent), and stores the event id as the
// object's generation. An object that already has a generation, uploaded
// or registered before, is left alone: Register returns it with
// Registered false.
func (a *API) Register(ctx context.Context, p caller.Principal, bucket, name string, opts RegisterOptions) (_ Object, err error) {
	ctx, span := tracer.Start(ctx, "storage.register")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.object", name))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	natsSubj, err := a.check(bucket, name)
	if err != nil {
		return Object{}, err
	}
	if opts.TimeCreated != "" {
		if _, perr := time.Parse(time.RFC3339Nano, opts.TimeCreated); perr != nil {
			return Object{}, fmt.Errorf("%w: timeCreated %q is not RFC 3339", ErrBadInput, opts.TimeCreated)
		}
	}
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return Object{}, fmt.Errorf("%w: this store cannot register objects", ErrBadInput)
	}
	if one, ok := a.Blobs.(interface{ oneRegistration() func() }); ok {
		defer one.oneRegistration()()
	}
	info, err := reg.Stat(ctx, key(bucket, name))
	if errors.Is(err, ErrNotFound) {
		// As for reads: a path the caller may not write is 403 either way.
		// The type is guessed from the name, since there is nothing stored.
		guess := mime.TypeByExtension(path.Ext(name))
		if guess == "" {
			guess = "application/octet-stream"
		}
		if _, derr := a.authorizeWrite(ctx, p, bucket, name, 0, guess, nil); derr != nil {
			return Object{}, derr
		}
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	ctype := info.ContentType
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	var stored *storagerules.File // for the rules it is there once it is registered
	if info.Generation != "" {
		stored = fileFor(name, info.Size, ctype)
	}
	dec, err := a.authorizeWrite(ctx, p, bucket, name, info.Size, ctype, stored)
	if err != nil {
		return Object{}, err
	}
	obj := Object{Bucket: bucket, Name: name, Size: info.Size, ContentType: ctype, MD5Hash: info.MD5Hash,
		Revision: dec.Revision, Generation: info.Generation}
	if info.Generation != "" {
		return obj, nil
	}
	if opts.dryRun {
		obj.Registered = true
		return obj, nil
	}
	ev, err := a.newObjectEvent(ctx, p, event.ObjectFinalized, bucket, name, dec.Revision)
	if err != nil {
		return Object{}, err
	}
	// The event goes first and the mark after it: a crash in between
	// leaves an unmarked object, which a re-run registers again (one event
	// too many, never one too few). Triggers see events at least once anyway.
	var seq uint64
	if !opts.NoEvent {
		seq, err = a.publish(ctx, natsSubj, ev, event.ObjectData{Bucket: bucket, Name: name, Size: info.Size,
			ContentType: ctype, MD5Hash: info.MD5Hash, Generation: ev.ID, TimeCreated: opts.TimeCreated})
		if err != nil {
			return Object{}, err
		}
		obj.EventID, obj.Sequence = ev.ID, seq
	}
	if err := reg.Mark(ctx, key(bucket, name), ctype, ev.ID); err != nil {
		return Object{}, fmt.Errorf("store: %w", err)
	}
	obj.Generation, obj.Registered = ev.ID, true
	return obj, nil
}

// Copy copies srcName to dstName inside bucket, and when move is true removes
// srcName after the copy is stored and finalized. Rules for readObject on
// srcName, writeObject on dstName with the source's actual size and content
// type, and (for moves) deleteObject on srcName are checked before copying.
func (a *API) Copy(ctx context.Context, p caller.Principal, bucket, srcName, dstName string, move bool) (_ Object, err error) {
	ctx, span := tracer.Start(ctx, "storage.copy")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.source", srcName),
		attribute.String("flyerbase.object", dstName), attribute.Bool("flyerbase.move", move))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	srcSubj, err := a.check(bucket, srcName)
	if err != nil {
		return Object{}, err
	}
	dstSubj, err := a.check(bucket, dstName)
	if err != nil {
		return Object{}, err
	}
	if srcName == dstName {
		return Object{}, fmt.Errorf("%w: source and destination must differ", ErrBadInput)
	}
	copier, ok := a.Blobs.(Copier)
	if !ok {
		return Object{}, fmt.Errorf("%w: this store cannot copy objects", ErrBadInput)
	}
	var del Deleter
	if move {
		del, ok = a.Blobs.(Deleter)
		if !ok {
			return Object{}, fmt.Errorf("%w: this store cannot delete objects", ErrBadInput)
		}
	}

	var info Info
	if reg, ok := a.Blobs.(Registry); ok {
		info, err = reg.Stat(ctx, key(bucket, srcName))
	} else {
		info.Size, info.ContentType, err = a.Blobs.Head(ctx, key(bucket, srcName))
	}
	if errors.Is(err, ErrNotFound) {
		guess := mime.TypeByExtension(path.Ext(srcName))
		if guess == "" {
			guess = "application/octet-stream"
		}
		if _, derr := a.authorizeRead(ctx, p, bucket, false, srcName, 0, guess, false); derr != nil {
			return Object{}, derr
		}
		if _, _, derr := a.authorizeNew(ctx, p, bucket, dstName, 0, guess); derr != nil {
			return Object{}, derr
		}
		if move {
			if _, derr := a.authorizeDelete(ctx, p, bucket, srcName, 0, guess, false); derr != nil {
				return Object{}, derr
			}
		}
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, fmt.Errorf("store: %w", err)
	}

	ctype := info.ContentType
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	if _, err := a.authorizeRead(ctx, p, bucket, false, srcName, info.Size, ctype, true); err != nil {
		return Object{}, err
	}
	writeDec, taken, err := a.authorizeNew(ctx, p, bucket, dstName, info.Size, ctype)
	if err != nil {
		return Object{}, err
	}
	var delDec rules.Decision
	if move {
		delDec, err = a.authorizeDelete(ctx, p, bucket, srcName, info.Size, ctype, true)
		if err != nil {
			return Object{}, err
		}
	}

	if taken && IsOnlyNew(ctx) {
		return Object{}, ErrTaken
	}

	finEv, err := a.newObjectEvent(ctx, p, event.ObjectFinalized, bucket, dstName, writeDec.Revision)
	if err != nil {
		return Object{}, err
	}
	writeDec, err = a.write(ctx, p, bucket, dstName, info.Size, ctype, writeDec, taken, func(ctx context.Context) error {
		return copier.Copy(ctx, key(bucket, srcName), key(bucket, dstName), ctype, finEv.ID)
	})
	if err != nil {
		return Object{}, err
	}
	finEv.RulesetRevision = writeDec.Revision

	obj := Object{
		Bucket:      bucket,
		Name:        dstName,
		Size:        info.Size,
		ContentType: ctype,
		MD5Hash:     info.MD5Hash,
		Revision:    writeDec.Revision,
		Generation:  finEv.ID,
	}
	seq, err := a.publish(ctx, dstSubj, finEv, event.ObjectData{
		Bucket:      bucket,
		Name:        dstName,
		Size:        info.Size,
		ContentType: ctype,
		MD5Hash:     info.MD5Hash,
		Generation:  finEv.ID,
	})
	if err != nil {
		return Object{}, err
	}
	obj.EventID, obj.Sequence = finEv.ID, seq

	if move {
		if err := del.Delete(ctx, key(bucket, srcName)); err != nil {
			return Object{}, fmt.Errorf("%w: %w", ErrMoveDeleteFailed, err)
		}
		delEv, err := a.newObjectEvent(ctx, p, event.ObjectDeleted, bucket, srcName, delDec.Revision)
		if err != nil {
			return Object{}, err
		}
		if _, err := a.publish(ctx, srcSubj, delEv, event.ObjectData{
			Bucket:      bucket,
			Name:        srcName,
			Size:        info.Size,
			ContentType: ctype,
			MD5Hash:     info.MD5Hash,
			Generation:  info.Generation,
		}); err != nil {
			return Object{}, err
		}
	}
	return obj, nil
}

// SignedURL authorizes a read and returns a URL to GET the object.
func (a *API) SignedURL(ctx context.Context, p caller.Principal, bucket, name string) (string, time.Time, error) {
	return a.signedURL(ctx, p, bucket, name, "")
}

// SignedDownloadURL authorizes a read and returns a signed GET URL with a
// Content-Disposition attachment header. If downloadName is empty, the last
// path segment of name is used.
func (a *API) SignedDownloadURL(ctx context.Context, p caller.Principal, bucket, name, downloadName string) (string, time.Time, error) {
	if _, err := a.check(bucket, name); err != nil {
		return "", time.Time{}, err
	}
	if downloadName == "" {
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			downloadName = name[i+1:]
		} else {
			downloadName = name
		}
	}
	if err := validateDownloadName(downloadName); err != nil {
		return "", time.Time{}, err
	}
	return a.signedURL(ctx, p, bucket, name, formatContentDisposition(downloadName))
}

func (a *API) signedURL(ctx context.Context, p caller.Principal, bucket, name, disposition string) (string, time.Time, error) {
	if _, err := a.check(bucket, name); err != nil {
		return "", time.Time{}, err
	}
	size, ctype, err := a.Blobs.Head(ctx, key(bucket, name))
	if errors.Is(err, ErrNotFound) {
		// Answer as a denial would for callers who may not read it.
		if _, derr := a.authorizeRead(ctx, p, bucket, false, name, 0, "application/octet-stream", false); derr != nil {
			return "", time.Time{}, derr
		}
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := a.authorizeRead(ctx, p, bucket, false, name, size, ctype, true); err != nil {
		return "", time.Time{}, err
	}
	ttl := a.URLTTL
	if ttl == 0 {
		ttl = 15 * time.Minute
	}
	var u string
	if disposition != "" {
		ds, ok := a.Blobs.(DispositionSigner)
		if !ok {
			return "", time.Time{}, fmt.Errorf("%w: this store cannot set a download name", ErrBadInput)
		}
		u, err = ds.SignGetWithDisposition(ctx, key(bucket, name), ttl, disposition)
	} else {
		u, err = a.Blobs.SignGet(ctx, key(bucket, name), ttl)
	}
	return u, time.Now().Add(ttl), err
}

func validateDownloadName(name string) error {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || name == "." || name == ".." {
		return fmt.Errorf("%w: download name %q", ErrBadInput, name)
	}
	for i := range len(name) {
		b := name[i]
		if b < 0x20 || b == 0x7f || b == '/' || b == '\\' {
			return fmt.Errorf("%w: download name %q", ErrBadInput, name)
		}
	}
	return nil
}

// formatContentDisposition returns an ASCII-only RFC 6266 / RFC 5987
// Content-Disposition attachment header for a validated download name.
func formatContentDisposition(name string) string {
	asciiOnly := true
	for i := range len(name) {
		if name[i] >= 0x80 {
			asciiOnly = false
			break
		}
	}
	if asciiOnly {
		var b strings.Builder
		b.WriteString(`attachment; filename="`)
		for i := range len(name) {
			if name[i] == '"' || name[i] == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(name[i])
		}
		b.WriteByte('"')
		return b.String()
	}
	var b strings.Builder
	b.WriteString("attachment; filename*=UTF-8''")
	for i := range len(name) {
		c := name[i]
		if isRFC5987AttrChar(c) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func isRFC5987AttrChar(c byte) bool {
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// authorizeDelete asks for deleteObject, and says whether there is such a file.
func (a *API) authorizeDelete(ctx context.Context, p caller.Principal, bucket, name string, size int64, ctype string, there bool) (rules.Decision, error) {
	return a.decide(ctx, p, bucket, "deleteObject", name, size, ctype, storedFile(name, size, ctype, there), map[string]any{})
}

// authorizeWrite asks for writeObject, with the file that has the name already, or nil.
func (a *API) authorizeWrite(ctx context.Context, p caller.Principal, bucket, name string, size int64, ctype string, stored *storagerules.File) (rules.Decision, error) {
	return a.decide(ctx, p, bucket, "writeObject", name, size, ctype, stored, map[string]any{"replaces": stored != nil})
}

// authorizeNew looks whether a file has the name, asks for writeObject with
// that, and says whether it is taken. If the store can't tell, the write fails.
func (a *API) authorizeNew(ctx context.Context, p caller.Principal, bucket, name string, size int64, ctype string) (dec rules.Decision, taken bool, err error) {
	stored, err := a.stored(ctx, bucket, name)
	if err != nil {
		// A write that only makes a new file is asked about as one: whoever may
		// not do that hears so, whatever the store says.
		if IsOnlyNew(ctx) {
			if _, denied := a.authorizeWrite(ctx, p, bucket, name, size, ctype, nil); denied != nil {
				return dec, false, denied
			}
		}
		return dec, false, err
	}
	dec, err = a.authorizeWrite(ctx, p, bucket, name, size, ctype, stored)
	return dec, stored != nil, err
}

// write has put store a file that dec allows. If somebody else takes a free name
// meanwhile, the rules are asked again, about the file that is there now.
func (a *API) write(ctx context.Context, p caller.Principal, bucket, name string, size int64, ctype string, dec rules.Decision, taken bool, put func(context.Context) error) (rules.Decision, error) {
	for try := 0; !taken; try++ {
		err := put(onlyNew(ctx))
		if err == nil {
			return dec, nil
		}
		if !errors.Is(err, ErrTaken) {
			return dec, fmt.Errorf("store: %w", err)
		}
		stored := &storagerules.File{} // only imported rules ask what it is
		if a.Firebase != nil {
			if stored, err = a.stored(ctx, bucket, name); err != nil {
				return dec, err
			}
		}
		if stored == nil { // it is gone again
			if try == 3 {
				return dec, ErrTaken
			}
			continue
		}
		if dec, err = a.authorizeWrite(ctx, p, bucket, name, size, ctype, stored); err != nil {
			return dec, err
		}
		if IsOnlyNew(ctx) {
			return dec, ErrTaken
		}
		taken = true
	}
	if err := put(ctx); err != nil {
		return dec, fmt.Errorf("store: %w", err)
	}
	return dec, nil
}

// stored is the file that has the name now, for the rules, or nil if none does.
func (a *API) stored(ctx context.Context, bucket, name string) (*storagerules.File, error) {
	size, ctype, err := a.Blobs.Head(ctx, key(bucket, name))
	if errors.Is(err, ErrNotFound) {
		return nil, nil //nolint:nilnil // nil is what the rules call null
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return fileFor(name, size, ctype), nil
}

// fileFor is a file as imported rules see it.
func fileFor(name string, size int64, ctype string) *storagerules.File {
	return &storagerules.File{Size: size, ContentType: cmp.Or(ctype, "application/octet-stream"), Name: name}
}

func storedFile(name string, size int64, ctype string, there bool) *storagerules.File {
	if !there {
		return nil
	}
	return fileFor(name, size, ctype)
}

// authorizeRead asks for readObject, and says whether the file is wanted for a listing and
// whether it is there.
func (a *API) authorizeRead(ctx context.Context, p caller.Principal, bucket string, listing bool, name string, size int64, ctype string, there bool) (rules.Decision, error) {
	return a.decide(ctx, p, bucket, "readObject", name, size, ctype, storedFile(name, size, ctype, there), map[string]any{"listing": listing})
}

// decide asks the rules about a file of this size and type. stored is the file that has
// the name, or nil.
func (a *API) decide(ctx context.Context, p caller.Principal, bucket, action, name string, size int64, ctype string, stored *storagerules.File, with map[string]any) (rules.Decision, error) {
	res, folders := a.entities(name, size, ctype)
	with["bucket"] = bucket
	with["params"] = pathParams(a.Paths, name)
	var lookup json.RawMessage
	if a.Firebase != nil {
		listing, _ := with["listing"].(bool)
		action = firebaseMethod(action, listing)
		ask := storagerules.Request{Bucket: bucket, Name: name, Method: action, Listing: listing, Auth: firebaseAuth(p), Time: a.now(ctx)}
		if !listing { // Firebase lists a folder, not its files one by one
			ask.Stored = stored
		}
		if action == "create" {
			ask.Incoming = fileFor(name, size, ctype)
		}
		with["matches"] = a.Firebase.Matches(ask)
		// What looks up a document, the rules service works out: it reads the commit log.
		var err error
		if lookup, err = a.Firebase.Lookup(ask); err != nil {
			return rules.Decision{}, err
		}
	}
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{Action: action, Resource: res, Entities: folders, Context: with, Lookup: lookup})
	if err != nil {
		if rules.IsBadInput(err) {
			return d, fmt.Errorf("%w: %w", ErrDenied, err)
		}
		return d, err
	}
	if !d.Allow {
		return d, ErrDenied
	}
	return d, nil
}

// firebaseAuth is request.auth of Firebase's rules: null for a visitor. An agent that acts
// for a user has the user's uid and no claims, since its own aren't the user's.
func firebaseAuth(p caller.Principal) any {
	who := p.Ref()
	switch {
	case who.Type == "Guest":
		return nil
	case p.Delegated():
		who = p.User()
	}
	auth := map[string]any{"token": map[string]any{}}
	for _, k := range []string{"uid", "token"} {
		if v, ok := who.Properties[k]; ok {
			auth[k] = v
		}
	}
	return auth
}

type requestTime struct{}

// atOneTime gives a request the time at which it came, for all that the rules are asked.
func (a *API) atOneTime(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestTime{}, a.now(r.Context()))))
	})
}

func (a *API) now(ctx context.Context) time.Time {
	if t, ok := ctx.Value(requestTime{}).(time.Time); ok {
		return t
	}
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// firebaseMethod is the method that Firebase's rules know an action by. An upload
// is a create there too if it replaces a file: update is for metadata alone.
func firebaseMethod(action string, listing bool) string {
	switch {
	case action == "readObject" && listing:
		return "list"
	case action == "readObject":
		return "get"
	case action == "writeObject":
		return "create"
	case action == "deleteObject":
		return "delete"
	}
	return action
}

// entities returns the StorageObject and its Folder chain:
// users/alice/a.png is in Folder::"users/alice", which is in Folder::"users".
func (a *API) entities(name string, size int64, ctype string) (rules.Ref, []rules.Ref) {
	segs := strings.Split(name, "/")
	var folders []rules.Ref
	for i := 1; i < len(segs); i++ {
		f := rules.Ref{Type: "Folder", ID: strings.Join(segs[:i], "/"), Properties: map[string]any{}}
		if i > 1 {
			f.Parents = []rules.Ref{{Type: "Folder", ID: strings.Join(segs[:i-1], "/")}}
		}
		folders = append(folders, f)
	}
	props := map[string]any{"path": name, "size": size, "contentType": ctype}
	owners := a.OwnerFolders
	if owners == nil {
		owners = []string{"users"}
	}
	if len(segs) >= 3 && slices.Contains(owners, segs[0]) {
		props["owner"] = segs[1]
	}
	res := rules.Ref{Type: "StorageObject", ID: name, Properties: props}
	if len(folders) > 0 {
		res.Parents = []rules.Ref{{Type: "Folder", ID: folders[len(folders)-1].ID}}
	}
	return res, folders
}

// check validates bucket and name and returns the event subject.
func (a *API) check(bucket, name string) (string, error) {
	if len(name) == 0 || len(name) > 1024 || !utf8.ValidString(name) || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return "", fmt.Errorf("%w: object name %q", ErrBadInput, name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "." || seg == ".." || strings.ContainsFunc(seg, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return "", fmt.Errorf("%w: object name %q", ErrBadInput, name)
		}
	}
	s, err := subject.Object(a.Project, a.Env, bucket, name)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	return s, nil
}

func (a *API) maxSize() int64 {
	if a.MaxSize > 0 {
		return a.MaxSize
	}
	return 32 << 20
}

// key is where an object lives in the physical bucket.
func key(bucket, name string) string { return bucket + "/" + name }

// Status maps an error to an HTTP status.
func Status(err error) int {
	switch {
	case errors.Is(err, caller.ErrUnauthenticated):
		return http.StatusUnauthorized
	case errors.Is(err, ErrBadInput), errors.Is(err, caller.ErrBadClaims):
		return http.StatusBadRequest
	case errors.Is(err, ErrDenied):
		return http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrTaken):
		return http.StatusPreconditionFailed
	case errors.Is(err, ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, rules.ErrUnavailable):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// ImportOptions are the options of Import.
type ImportOptions struct {
	// NoEvent registers without events, as RegisterOptions.NoEvent.
	NoEvent bool
	// DryRun reports what would be registered, and what would fail, and
	// changes nothing.
	DryRun bool
	// StartAfter resumes after this object name.
	StartAfter string
	// PageSize is how many names are listed at a time. Default 500.
	PageSize int
	// OnObject is called for each object, after it is handled.
	OnObject func(ImportResult)
}

// ImportResult is what Import did with one object.
type ImportResult struct {
	Name string `json:"name"`
	// Outcome is registered, known (registered before, or uploaded),
	// would_register (dry run) or failed.
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// ImportReport counts the outcomes of an Import.
type ImportReport struct {
	Registered    int    `json:"registered"`
	Known         int    `json:"known"`
	WouldRegister int    `json:"wouldRegister,omitempty"`
	Failed        int    `json:"failed"`
	Last          string `json:"last,omitempty"`
}

// Import registers every object under prefix in bucket, in name order. The
// original creation time is the store's idea of when the object was last
// written at its source (Info.Modified). Objects that fail are counted and
// reported and the walk goes on; a store error while listing stops it.
// Report.Last can be passed back as StartAfter to resume.
func (a *API) Import(ctx context.Context, p caller.Principal, bucket, prefix string, opts ImportOptions) (ImportReport, error) {
	var rep ImportReport
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return rep, fmt.Errorf("%w: this store cannot register objects", ErrBadInput)
	}
	if _, err := subject.Object(a.Project, a.Env, bucket, "x"); err != nil {
		return rep, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	size := opts.PageSize
	if size <= 0 {
		size = 500
	}
	base := key(bucket, "")
	after := ""
	if opts.StartAfter != "" {
		after = key(bucket, opts.StartAfter)
	}
	for {
		keys, err := reg.ListPage(ctx, base+prefix, after, size)
		if err != nil {
			return rep, fmt.Errorf("list: %w", err)
		}
		for _, k := range keys {
			name := strings.TrimPrefix(k, base)
			res := a.importOne(ctx, p, reg, bucket, name, k, opts)
			switch res.Outcome {
			case "registered":
				rep.Registered++
			case "known":
				rep.Known++
			case "would_register":
				rep.WouldRegister++
			default:
				rep.Failed++
			}
			rep.Last = name
			if opts.OnObject != nil {
				opts.OnObject(res)
			}
		}
		if len(keys) < size {
			return rep, nil
		}
		after = keys[len(keys)-1]
	}
}

func (a *API) importOne(ctx context.Context, p caller.Principal, reg Registry, bucket, name, k string, opts ImportOptions) ImportResult {
	info, err := reg.Stat(ctx, k)
	if err != nil {
		return ImportResult{Name: name, Outcome: "failed", Error: err.Error()}
	}
	if info.Generation != "" {
		return ImportResult{Name: name, Outcome: "known"}
	}
	ro := RegisterOptions{NoEvent: opts.NoEvent, dryRun: opts.DryRun}
	if !info.Modified.IsZero() {
		ro.TimeCreated = info.Modified.Format(time.RFC3339Nano)
	}
	obj, err := a.Register(ctx, p, bucket, name, ro)
	if err != nil {
		return ImportResult{Name: name, Outcome: "failed", Error: err.Error()}
	}
	if !obj.Registered {
		return ImportResult{Name: name, Outcome: "known"}
	}
	if opts.DryRun {
		return ImportResult{Name: name, Outcome: "would_register"}
	}
	return ImportResult{Name: name, Outcome: "registered"}
}
