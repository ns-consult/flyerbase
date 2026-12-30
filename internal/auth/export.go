package auth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// exportVersion is the format of Export. A reader refuses another one.
const exportVersion = 1

// exportStart is how a file from Export begins, which no Firebase export does.
const exportStart = `{"flyerbaseUsers":`

// exportHead is the first line of an export.
type exportHead struct {
	Version    int       `json:"flyerbaseUsers"`
	Project    string    `json:"project"`
	Env        string    `json:"env"`
	ExportedAt time.Time `json:"exportedAt"`
}

// exportEnd is its last line. Without it, the file is only a part.
type exportEnd struct {
	End   bool `json:"end"`
	Lines int  `json:"lines"`
}

// exportGone is the line of somebody who was deleted after theirs was written.
type exportGone struct {
	UID     string `json:"uid"`
	Deleted bool   `json:"deleted"`
}

// Export writes every user to w, one per line, as they are stored, and returns
// how many there are. Sign-ins and changes go on meanwhile: a user who changes
// is written again, and the last line about somebody counts. It fails if it
// can't read somebody's record.
func (d *Directory) Export(ctx context.Context, w io.Writer) (int, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return 0, fmt.Errorf("stream %s: %w", d.Stream(), err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	e := exporter{out: bufio.NewWriter(w), written: map[string]bool{}}
	if err := e.line(exportHead{Version: exportVersion, Project: d.Project, Env: d.Env, ExportedAt: time.Now().UTC()}); err != nil {
		return 0, err
	}
	err = newestOn(ctx, st, subject.AuthUsers(d.Project, d.Env), func(_ string, seq uint64, data []byte) {
		if context.Cause(ctx) != nil {
			return
		}
		if err := e.add(data); err != nil {
			cancel(fmt.Errorf("event %d of stream %s: %w", seq, d.Stream(), err))
		}
	})
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err != nil {
		return 0, fmt.Errorf("export the users: %w", err)
	}
	return len(e.written), e.end()
}

// exporter writes the lines of an export.
type exporter struct {
	out     *bufio.Writer
	written map[string]bool // whose last line is a record
	lines   int             // about users
}

func (e *exporter) line(v any) error {
	b, err := json.Marshal(v)
	if err == nil {
		_, err = e.out.Write(append(b, '\n'))
	}
	return err
}

// add writes what an identity event says of its user.
func (e *exporter) add(data []byte) error {
	uid, record, err := exported(data)
	switch {
	case err != nil:
		return err
	case record != nil:
		e.written[uid] = true
		e.lines++
		return e.line(record)
	case e.written[uid]:
		delete(e.written, uid)
		e.lines++
		return e.line(exportGone{UID: uid, Deleted: true})
	}
	return nil
}

func (e *exporter) end() error {
	if err := e.line(exportEnd{End: true, Lines: e.lines}); err != nil {
		return err
	}
	return e.out.Flush()
}

// exported is the record in an identity event, or nil if it is about somebody
// who was deleted.
func exported(data []byte) (uid string, record json.RawMessage, err error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return "", nil, err
	}
	if ev.Type == event.UserDeleted {
		return strings.TrimPrefix(ev.Subject, "users/"), nil, nil
	}
	u, err := parseRecord(ev.Data)
	if err != nil {
		return "", nil, err
	}
	return u.UID, ev.Data, nil
}

// parseRecord reads a user's record and loses nothing of it: numbers in the
// claims stay as they are written, and a field that this version doesn't know
// is an error.
func parseRecord(data []byte) (*User, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var u User
	if err := dec.Decode(&u); err != nil {
		return nil, err
	}
	if u.UID == "" {
		return nil, errors.New("the user has no id")
	}
	return &u, nil
}

// IsExport reports whether r starts like a file from Export, and reads nothing.
func IsExport(r *bufio.Reader) bool {
	b, _ := r.Peek(len(exportStart))
	return string(b) == exportStart
}

// ParseExport reads what Export wrote, for an Import. It takes no file that
// ends too early.
func ParseExport(r io.Reader) ([]ImportUser, error) {
	in := bufio.NewReader(r)
	next := func() ([]byte, error) {
		b, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the export ends too early: it is only a part of the file")
		}
		return b, err
	}
	b, err := next()
	if err != nil {
		return nil, err
	}
	var head exportHead
	if err := json.Unmarshal(b, &head); err != nil {
		return nil, fmt.Errorf("the export's first line: %w", err)
	}
	if head.Version != exportVersion {
		return nil, fmt.Errorf("the export has format %d, and this version reads %d", head.Version, exportVersion)
	}
	var users []ImportUser
	at, gone := map[string]int{}, map[string]bool{}
	for lines := 0; ; lines++ {
		if b, err = next(); err != nil {
			return nil, err
		}
		var kind struct {
			exportEnd
			exportGone
		}
		if err := json.Unmarshal(b, &kind); err != nil {
			return nil, fmt.Errorf("line %d of the export: %w", lines+2, err)
		}
		if kind.End {
			if kind.Lines != lines {
				return nil, fmt.Errorf("the export has %d lines about users, and says that it has %d", lines, kind.Lines)
			}
			break
		}
		if kind.Deleted {
			gone[kind.UID] = true
			continue
		}
		u, err := parseRecord(b)
		if err != nil {
			return nil, fmt.Errorf("line %d of the export: %w", lines+2, err)
		}
		delete(gone, u.UID)
		iu := ImportUser{
			UID: u.UID, Anonymous: u.Anonymous, Providers: u.Providers, Email: u.Email, EmailVerified: u.EmailVerified, DisplayName: u.DisplayName,
			Roles: u.Roles, Custom: u.Custom, Disabled: u.Disabled, CreatedAt: u.CreatedAt,
			EmailFrom: u.EmailFrom, DisplayNameFrom: u.DisplayNameFrom, UpgradedAt: u.UpgradedAt, ValidSince: u.ValidSince,
		}
		if i, ok := at[u.UID]; ok {
			users[i] = iu
			continue
		}
		at[u.UID] = len(users)
		users = append(users, iu)
	}
	kept := users[:0]
	for _, u := range users {
		if !gone[u.UID] {
			kept = append(kept, u)
		}
	}
	return kept, nil
}
