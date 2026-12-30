package desk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Alerts on a person's own phone or computer (docs/problems.md, "Alerts"): the desk tells
// a browser that its person turned alerts on in, by Web Push, when something waits for them.
// Only the few things below are worth that, each once, and none while they want to be left
// alone.

const (
	// AttackAlert is how long tests wait for an attack before somebody hears of it, and
	// FaultWithin how long a fault that a test shows waits for an agent to weigh it.
	AttackAlert = time.Hour
	// ReleaseAlert is how long nothing new may have come to what waits for a release,
	// so that one alert is for all of it.
	ReleaseAlert = 30 * time.Minute
	// maxAlertDevices is how many browsers one person can have alerts in.
	maxAlertDevices = 10
	maxDeviceName   = 60
	// alertLasts is how long a push service keeps an alert for a phone that is off, and
	// sentLasts how long the desk remembers one that no longer holds.
	alertLasts = 24 * time.Hour
	sentLasts  = 14 * 24 * time.Hour
	// alertTime is how long the desk tries to reach one browser's push service.
	alertTime = 10 * time.Second
)

// pushHosts are the push services of the browsers there are. A browser says itself where
// its alerts go, so without a list anybody could have the desk call any address. One that
// begins with a dot stands for every host below it.
var pushHosts = []string{"fcm.googleapis.com", ".push.services.mozilla.com", ".push.apple.com", ".notify.windows.com"}

// AlertSender takes an alert to a browser's push service: a messaging.WebPushProvider.
type AlertSender interface {
	Send(ctx context.Context, d messaging.Delivery) error
}

// AlertsIn asks where a person gets a problem's alerts, or changes that.
type AlertsIn struct {
	Problem string   `json:"problem" jsonschema:"the problem's id, from desk_problems"`
	On      *AlertOn `json:"on,omitempty" jsonschema:"a browser to send alerts to from now on"`
	Off     string   `json:"off,omitempty" jsonschema:"the id of a browser, from the list, that gets none any more"`
	Quiet   *Quiet   `json:"quiet,omitempty" jsonschema:"when to send none. What comes up then is told in one alert afterwards"`
	Test    bool     `json:"test,omitempty" jsonschema:"send one to all of your browsers now, to see that it arrives"`
}

// AlertOn is a browser to send alerts to.
type AlertOn struct {
	Subscription string `json:"subscription" jsonschema:"the browser's push subscription, as JSON text"`
	Name         string `json:"name,omitempty" jsonschema:"what to call it on the list, such as iPhone"`
}

// Quiet is a time of day in which a person gets no alerts. From and To are the same for
// somebody who always takes them.
type Quiet struct {
	From string `json:"from" jsonschema:"when it begins, as in 22:00"`
	To   string `json:"to" jsonschema:"when it ends, as in 07:00"`
	Zone string `json:"zone" jsonschema:"where that is the time, as in America/New_York"`
}

// AlertDevice is a browser that gets alerts. Where the desk sends them it tells nobody.
type AlertDevice struct {
	ID   string    `json:"id"`
	Name string    `json:"name,omitempty"`
	At   time.Time `json:"at"`
}

// AlertsOut is where a person gets a problem's alerts, and when they don't want any. Quiet
// is missing until they said so. ID is the browser that was just added.
type AlertsOut struct {
	Devices []AlertDevice `json:"devices"`
	Quiet   *Quiet        `json:"quiet,omitempty"`
	ID      string        `json:"id,omitempty"`
}

// alertDevice is a browser as the desk keeps it.
type alertDevice struct {
	AlertDevice
	Subscription string `json:"subscription"`
}

// sentAlert is something that a person has been told of.
type sentAlert struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

// personAlerts is what the desk keeps of one person's alerts on one problem.
type personAlerts struct {
	Problem string        `json:"problem"`
	Holder  string        `json:"holder"`
	Devices []alertDevice `json:"devices"`
	Quiet   *Quiet        `json:"quiet,omitempty"`
	Sent    []sentAlert   `json:"sent"`

	version uint64 // the document's, or 0 if there is none yet
}

func (a personAlerts) path() string { return "alerts/" + a.Problem + "-" + lockerID(a.Holder) }

func (a personAlerts) out() AlertsOut {
	out := AlertsOut{Devices: []AlertDevice{}, Quiet: a.Quiet}
	for _, d := range a.Devices {
		out.Devices = append(out.Devices, d.AlertDevice)
	}
	return out
}

func (a personAlerts) told(key string) bool {
	return slices.ContainsFunc(a.Sent, func(s sentAlert) bool { return s.Key == key })
}

func alertsOf(doc dataapi.Doc) (personAlerts, error) {
	a := personAlerts{version: doc.Version}
	b, err := json.Marshal(doc.Data)
	if err == nil {
		err = json.Unmarshal(b, &a)
	}
	if err != nil {
		return a, fmt.Errorf("%s: %w", doc.Path, err)
	}
	return a, nil
}

// clock is the minutes since midnight that a time of day such as 07:30 stands for.
func clock(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is no time of day: write it as in 22:00", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (q Quiet) check() error {
	for _, s := range []string{q.From, q.To} {
		if _, err := clock(s); err != nil {
			return err
		}
	}
	// "" and "Local" would be wherever the desk runs.
	if _, err := time.LoadLocation(q.Zone); err != nil || q.Zone == "" || q.Zone == "Local" {
		return fmt.Errorf("%q is no time zone: write it as in America/New_York", q.Zone)
	}
	return nil
}

// at says whether t is in the quiet time.
func (q *Quiet) at(t time.Time) bool {
	if q == nil || q.check() != nil {
		return false
	}
	zone, _ := time.LoadLocation(q.Zone)
	from, _ := clock(q.From)
	to, _ := clock(q.To)
	t = t.In(zone)
	now := t.Hour()*60 + t.Minute()
	if from <= to {
		return from <= now && now < to
	}
	return now >= from || now < to
}

// pushable refuses a subscription that no browser gave, or whose address isn't that of a
// push service.
func pushable(subscription string) (*messaging.Subscription, error) {
	if len(subscription) > 4096 {
		return nil, errors.New("the subscription is longer than any browser's")
	}
	s, _, _, err := messaging.ParseSubscription(subscription)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Port() != "" || u.User != nil || !slices.ContainsFunc(pushHosts, func(h string) bool {
		return u.Hostname() == h || h[0] == '.' && strings.HasSuffix(u.Hostname(), h)
	}) {
		return nil, errors.New("the subscription's address isn't that of a push service which the desk knows")
	}
	return s, nil
}

// alertSender is what sends alerts, or nil on a desk that can't.
func (d *Desk) alertSender() AlertSender {
	if d.Push == nil {
		return nil
	}
	return d.Push()
}

// Alerts says where a person gets a problem's alerts, after it has changed what in says.
func (d *Desk) Alerts(ctx context.Context, as Client, person string, in AlertsIn) (AlertsOut, error) {
	push := d.alertSender()
	if push == nil {
		return AlertsOut{}, errors.New("this desk sends no alerts: it has no key for that")
	}
	pd, err := as.Get(ctx, "problems/"+in.Problem)
	if err != nil {
		return AlertsOut{}, err
	}
	if p := problemOf(in.Problem, pd.Data); !p.works(Caller{Person: person}) {
		return AlertsOut{}, fmt.Errorf("%w: alerts are for those who work on the problem", ErrNotAllowed)
	}
	var id string
	is, err := d.changeAlerts(ctx, in.Problem, person, func(a *personAlerts) error {
		id, err = a.change(in, d.now())
		return err
	})
	if err != nil {
		return AlertsOut{}, err
	}
	if in.Test {
		if is, err = d.testAlert(ctx, push, is); err != nil {
			return AlertsOut{}, err
		}
	}
	out := is.out()
	out.ID = id
	return out, nil
}

// change does what in says, and returns the id of the browser that it adds.
func (a *personAlerts) change(in AlertsIn, now time.Time) (string, error) {
	if in.Quiet != nil {
		if err := in.Quiet.check(); err != nil {
			return "", err
		}
		q := *in.Quiet
		a.Quiet = &q
	}
	if in.Off != "" {
		// One that went by itself meanwhile is off too.
		a.Devices = slices.DeleteFunc(a.Devices, func(v alertDevice) bool { return v.ID == in.Off })
	}
	if in.On == nil {
		return "", nil
	}
	sub, err := pushable(in.On.Subscription)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(in.On.Name)
	if utf8.RuneCountInString(name) > maxDeviceName || !utf8.ValidString(name) || problems.Hides(name) || strings.Contains(name, "\n") {
		return "", fmt.Errorf("the browser's name: use at most %d characters, on one line, and none that nobody sees", maxDeviceName)
	}
	v := alertDevice{AlertDevice: AlertDevice{ID: newDeviceID(), Name: name, At: now}, Subscription: in.On.Subscription}
	// The same browser once more: it may have new keys.
	for i, old := range a.Devices {
		if was, err := pushable(old.Subscription); err == nil && was.Endpoint == sub.Endpoint {
			v.ID, v.At = old.ID, old.At
			a.Devices[i] = v
			return v.ID, nil
		}
	}
	if len(a.Devices) >= maxAlertDevices {
		return "", fmt.Errorf("%d browsers get your alerts already: turn one off first", len(a.Devices))
	}
	a.Devices = append(a.Devices, v)
	return v.ID, nil
}

func newDeviceID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// changeAlerts has change work on what the desk keeps of a person's alerts, and writes it if
// that is different then. It does so again if somebody else wrote it meanwhile.
func (d *Desk) changeAlerts(ctx context.Context, problemID, person string, change func(*personAlerts) error) (personAlerts, error) {
	for i := 1; ; i++ {
		q := ofProblem("alerts", problemID)
		q.Where = append(q.Where, query.Filter{Field: "holder", Op: "==", Value: person})
		docs, err := d.Data.QueryLatest(ctx, q)
		if err != nil {
			return personAlerts{}, noAlerts(err)
		}
		a := personAlerts{Problem: problemID, Holder: person}
		if len(docs) > 0 {
			if a, err = alertsOf(docs[0]); err != nil {
				return a, err
			}
		}
		was, err := json.Marshal(a)
		if err != nil {
			return a, err
		}
		if err := change(&a); err != nil {
			return a, err
		}
		if is, err := json.Marshal(a); err != nil || string(is) == string(was) {
			return a, err
		}
		if a.version, err = d.writeAlerts(ctx, a); status(err) != http.StatusConflict || i == tries {
			return a, noAlerts(err)
		}
	}
}

// writeAlerts writes a in place of the version that it was read as.
func (d *Desk) writeAlerts(ctx context.Context, a personAlerts) (uint64, error) {
	w := dataapi.BatchWrite{Op: "create", Path: a.path(), Data: map[string]any{"devices": orNone(a.Devices), "sent": orNone(a.Sent)}}
	if a.Quiet != nil {
		w.Data["quiet"] = a.Quiet
	}
	if a.version == 0 {
		w.Data["problem"], w.Data["holder"] = a.Problem, a.Holder
	} else {
		w.Op, w.UpdateMask, w.IfVersion = "update", []string{"devices", "sent", "quiet"}, &a.version
	}
	res, err := d.Data.Commit(ctx, w)
	if err != nil {
		return a.version, err
	}
	return res.Writes[0].Version, nil
}

func orNone[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

func noAlerts(err error) error {
	if status(err) == http.StatusForbidden { // a desk that is rolled out before the rules that know alerts
		return errors.New("this desk can't keep alerts yet; try again in a few minutes")
	}
	return err
}

// alert is something that a person is told of, once for its key.
type alert struct {
	key, title, body, link string
}

// alertsFor are what waits for a person on a problem at now. As says where its agents are.
func (b *board) alertsFor(person string, p problem, tasks []TaskStatus, as []AgentStatus, now time.Time) []alert {
	if !p.works(Caller{Person: person}) {
		return nil
	}
	var out []alert
	of := "?problem=" + url.QueryEscape(p.id)
	if p.owns(person) {
		for _, ts := range tasks {
			for _, r := range b.unweighed(ts) {
				if now.Sub(r.At) < FaultWithin {
					continue
				}
				a := alert{key: "fault-" + r.Test.Card, title: "A proven fault waits for you", body: ts.Title + ": " + shorten(r.Says, 160), link: "/problems/" + of + "&task=" + url.QueryEscape(ts.Task)}
				if ts.Hold != nil {
					a.link = "/release/" + of + "#look-" + url.PathEscape(ts.Task)
				}
				out = append(out, a)
			}
		}
	}
	for _, ts := range tasks {
		for _, a := range ts.Attention {
			if a.Reason != NeedsAttack || now.Sub(a.since) < AttackAlert || !slices.Contains(b.mayAttack(a.spec, p, as), person) {
				continue
			}
			out = append(out, alert{key: "attack-" + a.spec, title: "Tests wait for an attack",
				body: ts.Title + ": nobody has tried to cheat its tests, and no agent that may is awake.", link: "/mine/" + of})
		}
	}
	if p.owns(person) {
		if n, last := b.toRelease(p, tasks); n > 0 && now.Sub(last) >= ReleaseAlert {
			key := "release-first"
			if r := lastRelease(tasks); r != nil {
				key = "release-after-" + r.Commit
			}
			out = append(out, alert{key: key, title: "A release is ready",
				body: fmt.Sprintf("%s %s for your yes.", changesWord(n), plural(n, "waits", "wait")), link: "/release/" + of})
		}
	}
	return out
}

// unweighed are the objections to a task's change that a test bears out, and that neither
// an agent nor an owner of the problem has weighed. A released change is past that.
func (b *board) unweighed(ts TaskStatus) []Reading {
	if ts.passing == nil || ts.Released != nil {
		return nil
	}
	id := lastSegment(ts.passing.Path)
	return slices.DeleteFunc(slices.Clone(b.readings[id]), func(r Reading) bool {
		return !r.Objects || !r.shown() || r.Test.Opinion != nil || b.admitted[harmless(id, r.Test.Card)] != nil
	})
}

// mayAttack are the people one of whose agents may attack a spec, and who can wake it: those
// whose agents were at the desk lately, or else the problem's owners.
func (b *board) mayAttack(specID string, p problem, as []AgentStatus) []string {
	spec := b.specs[specID]
	task := b.tasks[str(spec.Data, "task")]
	var out []string
	for _, a := range as {
		if a.Agent == "" || strings.HasPrefix(a.Holder, "agent:") || slices.Contains(out, a.Holder) {
			continue
		}
		by := Assistant{Agent: a.Agent, Person: a.Holder, Model: a.Model}
		if p.notIndependent(by, spec.Data, task.Data) == "" && b.barred(by, specID) == "" {
			out = append(out, a.Holder)
		}
	}
	if len(out) == 0 {
		return append([]string{p.owner}, p.owners...)
	}
	return out
}

// toRelease is how many changes are on the problem's branch for its owner to release, and
// when the newest of them passed.
func (b *board) toRelease(p problem, tasks []TaskStatus) (int, time.Time) {
	n, last := 0, time.Time{}
	if p.branch == "" || b.branch == nil {
		return n, last
	}
	for _, ts := range tasks {
		if ts.State == StateClosed || ts.Released != nil || ts.passing == nil || ts.Hold != nil || !b.branch.Has(lastSegment(ts.passing.Path)) ||
			b.branch.Releases && ts.Approved != nil {
			continue
		}
		n, last = n+1, latest(last, ts.at)
	}
	return n, last
}

// shorten keeps the first so many characters of s, on one line.
func shorten(s string, most int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > most {
		return strings.TrimSpace(string(r[:most-1])) + "…"
	}
	return string(r)
}

// inOne makes one alert of several on a problem. It leads to the page that shows them all.
func inOne(problemID string, as []alert) alert {
	if len(as) == 1 {
		return as[0]
	}
	out := alert{title: fmt.Sprintf("%d things wait for you", len(as)), link: "/mine/?problem=" + url.QueryEscape(problemID)}
	var lines []string
	for i, a := range as {
		switch {
		case i < 4:
			lines = append(lines, shorten(a.title+". "+a.body, 120))
		case i == 4:
			lines = append(lines, fmt.Sprintf("And %d more.", len(as)-i))
		}
	}
	out.body = strings.Join(lines, "\n")
	return out
}

// AlertAll tells people what waits for them now, on every problem. The desk runs it beside
// its sweep. Replicas may do it at once: whoever writes first that something is told tells it.
func (d *Desk) AlertAll(ctx context.Context) error {
	push := d.alertSender()
	if push == nil {
		return nil
	}
	docs, err := d.Data.Query(ctx, query.Query{Collection: "problems"})
	if err != nil {
		return err
	}
	var errs []error
	for _, doc := range docs {
		id := lastSegment(doc.Path)
		if err := d.alertOn(ctx, push, id); err != nil {
			errs = append(errs, fmt.Errorf("problem %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Desk) alertOn(ctx context.Context, push AlertSender, problemID string) error {
	docs, err := d.Data.QueryLatest(ctx, ofProblem("alerts", problemID))
	if status(err) == http.StatusForbidden { // the rules don't know alerts yet, so nobody has any
		return nil
	}
	if err != nil {
		return err
	}
	now := d.now()
	var all []personAlerts
	for _, doc := range docs {
		a, err := alertsOf(doc)
		if err != nil {
			return err
		}
		if len(a.Devices) > 0 && !a.Quiet.at(now) {
			all = append(all, a)
		}
	}
	if len(all) == 0 {
		return nil
	}
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return err
	}
	b, tasks, agents, err := d.standingFor(ctx, Caller{}, p, now)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range all {
		if err := d.tell(ctx, push, a, b.alertsFor(a.Holder, p, tasks, agents, now), now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tell sends a person one alert for all of those that they haven't had. It writes them down
// first, so that nobody gets one twice, and takes that back if no push service took it.
func (d *Desk) tell(ctx context.Context, push AlertSender, a personAlerts, holds []alert, now time.Time) error {
	fresh := slices.DeleteFunc(slices.Clone(holds), func(x alert) bool { return a.told(x.key) })
	if len(fresh) == 0 {
		return nil
	}
	a.Sent = slices.DeleteFunc(a.Sent, func(s sentAlert) bool {
		return now.Sub(s.At) > sentLasts && !slices.ContainsFunc(holds, func(x alert) bool { return x.key == s.Key })
	})
	for _, x := range fresh {
		a.Sent = append(a.Sent, sentAlert{Key: x.key, At: now})
	}
	var err error
	if a.version, err = d.writeAlerts(ctx, a); status(err) == http.StatusConflict {
		return nil // another replica tells it, or its person changed something: a minute later is soon enough
	} else if err != nil {
		return err
	}
	took, gone, err := d.send(ctx, push, a.Devices, inOne(a.Problem, fresh))
	later := took == 0 && err != nil && !permanent(err)
	if len(gone) > 0 || later {
		_, werr := d.changeAlerts(ctx, a.Problem, a.Holder, func(is *personAlerts) error {
			is.without(gone)
			if later {
				is.Sent = slices.DeleteFunc(is.Sent, func(s sentAlert) bool {
					return slices.ContainsFunc(fresh, func(x alert) bool { return x.key == s.Key })
				})
			}
			return nil
		})
		err = errors.Join(err, werr)
	}
	return err
}

func permanent(err error) bool {
	var p messaging.Permanent
	return errors.As(err, &p)
}

// without takes out the browsers whose push service knows them no more.
func (a *personAlerts) without(gone []alertDevice) {
	a.Devices = slices.DeleteFunc(a.Devices, func(v alertDevice) bool {
		return slices.ContainsFunc(gone, func(g alertDevice) bool { return g.Subscription == v.Subscription })
	})
}

// send takes an alert to browsers, and says how many push services took it, which browsers
// are gone, and what went wrong with others.
func (d *Desk) send(ctx context.Context, push AlertSender, to []alertDevice, a alert) (took int, gone []alertDevice, err error) {
	for _, v := range to {
		serr := d.sendTo(ctx, push, v, a)
		switch {
		case serr == nil:
			took++
		case errors.Is(serr, messaging.ErrUnregistered):
			gone = append(gone, v)
		default:
			slog.WarnContext(ctx, "an alert didn't get to a browser", "browser", v.ID, "err", serr)
			err = serr
		}
	}
	return took, gone, err
}

func (d *Desk) sendTo(ctx context.Context, push AlertSender, to alertDevice, a alert) error {
	if _, err := pushable(to.Subscription); err != nil {
		return messaging.Permanent{Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, alertTime)
	defer cancel()
	return push.Send(ctx, messaging.Delivery{MessageID: newDeviceID(), Token: messaging.Registration{Provider: messaging.WebPush, Token: to.Subscription},
		Message: messaging.Message{Notification: &messaging.Notification{Title: a.title, Body: a.body, Link: d.PagesURL + a.link},
			TTLSeconds: int(alertLasts / time.Second), Priority: "high"}})
}

// testAlert sends an alert to all of a person's browsers now, also in their quiet time.
func (d *Desk) testAlert(ctx context.Context, push AlertSender, a personAlerts) (personAlerts, error) {
	if len(a.Devices) == 0 {
		return a, errors.New("none of your browsers gets alerts: turn them on in one first")
	}
	took, gone, err := d.send(ctx, push, a.Devices, alert{title: "Alerts work", body: "This is what one looks like. A tap opens the page that it is about.",
		link: "/mine/?problem=" + url.QueryEscape(a.Problem)})
	if len(gone) > 0 {
		var werr error
		if a, werr = d.changeAlerts(ctx, a.Problem, a.Holder, func(is *personAlerts) error { is.without(gone); return nil }); werr != nil {
			return a, werr
		}
	}
	switch {
	case took > 0:
		return a, nil
	case err != nil:
		return a, errors.New("no push service took it: try again in a minute")
	}
	return a, errors.New("your browser stopped taking alerts, so it is off the list: turn them on in it again")
}
