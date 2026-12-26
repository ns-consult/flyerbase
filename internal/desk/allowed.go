package desk

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// AllowedPath is where an agent's sign-in waits that a person allowed on the page at
// /allow/, for the command on another machine that asked for it (#818). Its last
// part is the request's id, a hash of the public key that the command made for
// it. The page seals the sign-in to that key, so the desk passes on what it
// can't read. docs/problems.md, "An agent on a machine that you can't reach",
// says how.
const AllowedPath = "/allowed/"

const (
	// AllowFor is how long a request may be allowed, and how long what was
	// allowed waits. A person can be away for hours when an agent asks, and an
	// agent in the cloud can be asleep when they press Allow.
	AllowFor = 24 * time.Hour
	// giveAgain is how long the command that has picked one up may ask for it
	// again, in case the answer didn't reach it.
	giveAgain = time.Minute
	// maxSealed is the largest one, and maxAllowed is how many the desk keeps, at
	// most maxAllowedEach of them from one person.
	maxSealed      = 8 << 10
	maxAllowed     = 1000
	maxAllowedEach = 20
)

// allowedID is the form of a request's id: half of a SHA-256, in hex.
var allowedID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Sealed is an agent's sign-in that only the command that asked for it can open: the
// page's own public key for this one, and the box that it made with it.
type Sealed struct {
	Key string `json:"key"`
	Box string `json:"box"`
}

// AllowedState says where a sign-in is that a person allowed.
type AllowedState struct {
	// Collected is set once the command has picked it up.
	Collected bool `json:"collected"`
}

// allowed keeps the sealed sign-ins in this process's memory. Those that nobody has
// picked up are gone when the desk starts again, and their person presses Allow
// once more.
type allowed struct {
	auth caller.Authenticator
	now  func() time.Time

	mu   sync.Mutex
	kept map[string]*keptSealed
}

type keptSealed struct {
	Sealed
	person string
	// until is when the desk forgets the request, and collected when the command
	// first picked the sign-in up.
	until, collected time.Time
}

// Allowed serves AllowedPath. A signed-in person leaves a sealed sign-in there, whoever
// knows its id picks it up, and with ?state the page asks whether that has
// happened. An id is good for one sign-in: the first one stays.
func (s *Server) Allowed() http.Handler {
	return &allowed{auth: s.Auth, now: time.Now, kept: map[string]*keptSealed{}}
}

func (a *allowed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.URL.Path[len(AllowedPath):]
	if !allowedID.MatchString(id) {
		http.Error(w, "no such request", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.give(w, id, r.URL.Query().Has("state"))
	case http.MethodPost:
		a.take(w, r, id)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "GET or POST", http.StatusMethodNotAllowed)
	}
}

// tidy forgets the requests whose day is over, and empties the boxes that were picked
// up.
func (a *allowed) tidy(now time.Time) {
	for id, k := range a.kept {
		switch {
		case !now.Before(k.until):
			delete(a.kept, id)
		case !k.collected.IsZero() && now.Sub(k.collected) > giveAgain:
			k.Sealed = Sealed{}
		}
	}
}

func (a *allowed) give(w http.ResponseWriter, id string, state bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.tidy(now)
	k := a.kept[id]
	if k == nil {
		http.Error(w, "nobody has allowed it yet", http.StatusNotFound)
		return
	}
	var out any = AllowedState{Collected: !k.collected.IsZero()}
	if !state {
		if k.Sealed == (Sealed{}) {
			http.Error(w, "it was picked up already", http.StatusGone)
			return
		}
		if k.collected.IsZero() {
			k.collected = now
		}
		out = k.Sealed
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (a *allowed) take(w http.ResponseWriter, r *http.Request, id string) {
	p, err := a.auth.Principal(r)
	if err != nil || p.AuthType != event.AuthUser {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "a signed-in person allows it", http.StatusUnauthorized)
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSealed))
	var s Sealed
	if err != nil || json.Unmarshal(b, &s) != nil || s.Key == "" || s.Box == "" {
		http.Error(w, "want a key and a box, of 8 KiB at most, as JSON", http.StatusBadRequest)
		return
	}
	switch err := a.keep(id, s, p.ID); {
	case errors.Is(err, errAllowedAlready):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

var (
	errAllowedAlready = errors.New("this link was used already")
	errAllowedMany    = errors.New("too many sign-ins wait to be picked up: try again later")
)

// keep puts a sealed sign-in there, unless its id had one in the last day.
func (a *allowed) keep(id string, s Sealed, person string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.tidy(now)
	if a.kept[id] != nil {
		return errAllowedAlready
	}
	theirs := 0
	for _, k := range a.kept {
		if k.person == person {
			theirs++
		}
	}
	if len(a.kept) >= maxAllowed || theirs >= maxAllowedEach {
		return errAllowedMany
	}
	a.kept[id] = &keptSealed{Sealed: s, person: person, until: now.Add(AllowFor)}
	return nil
}
