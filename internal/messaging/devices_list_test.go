package messaging

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// devicesWorld is a Messaging API whose rules let some callers manage some devices.
type devicesWorld struct {
	t     *testing.T
	e     Env
	url   string
	asked *devicesRules
}

// devicesRules answers for manageDevice with may, and says no to all else.
type devicesRules struct {
	mu   sync.Mutex
	may  func(subject, id string, owner any) (bool, error)
	reqs []rules.Request
}

func (r *devicesRules) Evaluate(_ context.Context, q rules.Request) (rules.Decision, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, q)
	if q.Action != "manageDevice" || q.Resource.Type != "Device" || r.may == nil {
		return rules.Decision{}, nil
	}
	ok, err := r.may(q.Subject.Type+" "+q.Subject.ID, q.Resource.ID, q.Resource.Properties["owner"])
	return rules.Decision{Allow: ok}, err
}

// set changes who may do what, and forgets what was asked.
func (r *devicesRules) set(may func(subject, id string, owner any) (bool, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.may, r.reqs = may, nil
}

func (r *devicesRules) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func devicesNew(t *testing.T) *devicesWorld {
	t.Helper()
	return devicesOn(t, setup(t))
}

func devicesOn(t *testing.T, e Env) *devicesWorld {
	t.Helper()
	w := &devicesWorld{t: t, e: e, asked: &devicesRules{}}
	w.url = devicesServe(t, &API{Env: e, Rules: w.asked, Source: "//test/messaging", TrustPayloadHeader: true})
	return w
}

func devicesServe(t *testing.T, a *API) string {
	t.Helper()
	mux := http.NewServeMux()
	a.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// devicesAsk sends one request and gives the status and the body.
func devicesAsk(t *testing.T, claims *caller.Claims, method, address string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claims != nil {
		b, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if kind := res.Header.Get("Content-Type"); len(b) > 0 && !strings.HasPrefix(kind, "application/json") {
		t.Errorf("%s %s: the answer is %q, want JSON", method, address, kind)
	}
	return res.StatusCode, string(b)
}

const devicesPath = "/v1/messaging/devices"

func (w *devicesWorld) get(claims *caller.Claims, path string) (int, string) {
	w.t.Helper()
	return devicesAsk(w.t, claims, http.MethodGet, w.url+devicesPath+path)
}

// devicesOne is a device as the API shows it.
type devicesOne struct {
	id, provider string
	topics       []string
}

func (d devicesOne) json() map[string]any {
	topics := []any{}
	for _, t := range slices.Sorted(slices.Values(d.topics)) {
		topics = append(topics, t)
	}
	return map[string]any{"id": d.id, "provider": d.provider, "topics": topics}
}

// lists checks that a list has exactly these devices, in the order of their ids.
func (w *devicesWorld) lists(what string, claims *caller.Claims, query string, want ...devicesOne) {
	w.t.Helper()
	status, body := w.get(claims, query)
	devicesAre(w.t, what, status, body, want...)
}

func devicesAre(t *testing.T, what string, status int, body string, want ...devicesOne) {
	t.Helper()
	want = slices.Clone(want)
	slices.SortFunc(want, func(a, b devicesOne) int { return strings.Compare(a.id, b.id) })
	list := []any{}
	for _, d := range want {
		list = append(list, d.json())
	}
	devicesSame(t, what, status, body, map[string]any{"devices": list})
}

func devicesSame(t *testing.T, what string, status int, body string, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK || !reflect.DeepEqual(got, want) {
		b, _ := json.Marshal(want)
		t.Errorf("%s: %d %.1500s\nwant 200 %.1500s", what, status, body, b)
	}
}

// shows checks the answer about one device.
func (w *devicesWorld) shows(what string, claims *caller.Claims, d devicesOne) {
	w.t.Helper()
	status, body := w.get(claims, "/"+d.id)
	devicesSame(w.t, what, status, body, d.json())
}

// refuses checks for a status, and that nothing of the devices is told.
func (w *devicesWorld) refuses(what string, claims *caller.Claims, path string, want int, secret ...string) {
	w.t.Helper()
	status, body := w.get(claims, path)
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.Error == "" || status != want {
		w.t.Errorf("%s: %d %.300s, want %d with an error", what, status, body, want)
	}
	for _, s := range append(secret, `"devices"`, `"topics"`) {
		if strings.Contains(body, s) {
			w.t.Errorf("%s: the refusal tells %q: %.300s", what, s, body)
		}
	}
}

func devicesWord(prefix string) string { return fmt.Sprintf("%s-%x", prefix, rand.Uint32()) }

// add registers a device and puts it in topics.
func (w *devicesWorld) add(provider, token, uid string, topics ...string) devicesOne {
	w.t.Helper()
	ctx := context.Background()
	r, err := w.e.Register(ctx, provider, token, uid, origin)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, i := range rand.Perm(len(topics)) {
		if err := w.e.Subscribe(ctx, topics[i], r.ID, origin); err != nil {
			w.t.Fatal(err)
		}
	}
	return devicesOne{r.ID, provider, topics}
}

func devicesUser(uid string) *caller.Claims { return &caller.Claims{Sub: uid} }

// Everybody gets their own devices with the topics, sorted, without any rule being asked.
func TestDevicesOwn(t *testing.T) {
	w := devicesNew(t)
	w.asked.set(func(string, string, any) (bool, error) { return false, errors.New("the rules are gone") })
	alice, bob, anon := devicesWord("alice"), devicesWord("bob"), devicesWord("anon")
	news, offers := devicesWord("news"), devicesWord("Offers")
	tokens := []string{devicesWord("phone-token"), devicesWord("tablet-token"), devicesWord("other-token"), devicesWord("anon-token"), devicesWord("guest-token")}
	browser := newBrowser(t, "https://push.example/"+devicesWord("browser"))
	phone := w.add(FCM, tokens[0], alice, news, offers, "_z", "-1", "9", "Z", "a")
	tablet := w.add(APNs, tokens[1], alice)
	web := w.add(WebPush, browser.token, alice, news)
	bobs := w.add(FCM, tokens[2], bob, offers)
	anons := w.add(APNs, tokens[3], anon, news)
	guests := w.add(FCM, tokens[4], "", news, offers)

	before := w.state()
	w.lists("alice's own devices", devicesUser(alice), "", phone, tablet, web)
	w.lists("alice's own devices by her id", devicesUser(alice), "?uid="+alice, phone, tablet, web)
	w.lists("bob's own device", devicesUser(bob), "", bobs)
	w.lists("the device of an anonymous sign-in", &caller.Claims{Sub: anon, Anonymous: true}, "", anons)
	w.lists("the same by the id of that sign-in", &caller.Claims{Sub: anon, Anonymous: true}, "?uid="+anon, anons)
	w.lists("somebody without devices", devicesUser(devicesWord("nobody")), "")
	w.lists("somebody whose id only begins like alice's", devicesUser(alice[:len(alice)-1]), "")
	for _, d := range []devicesOne{phone, tablet, web} {
		w.shows("one of alice's own devices", devicesUser(alice), d)
	}
	w.shows("the device of an anonymous sign-in", &caller.Claims{Sub: anon, Anonymous: true}, anons)
	// A device without an owner is for whoever knows its id.
	w.shows("a guest's device, asked for by a guest", nil, guests)
	w.shows("a guest's device, asked for by alice", devicesUser(alice), guests)
	w.shows("a guest's device, asked for by a service", &caller.Claims{Sub: "notifier", Kind: "workload"}, guests)
	if n := w.asked.count(); n > 0 {
		t.Errorf("the rules are asked %d times about somebody's own devices and a guest's, want not at all", n)
	}
	// What isn't a user has no devices of its own, also under a user's name.
	for _, kind := range []string{"workload", "agent"} {
		w.lists("a "+kind+" with alice's name", &caller.Claims{Sub: alice, Kind: kind}, "")
	}
	w.lists("an agent that acts for alice", &caller.Claims{Sub: devicesWord("agent"), Kind: "agent", ActOnBehalf: alice}, "")
	if after := w.state(); after != before {
		t.Errorf("the registry was at %v before anybody asked and is at %v now, want no change", before, after)
	}

	// No push token, nor a part of a browser's subscription, is in any answer.
	secrets := slices.Concat(tokens, []string{"push.example", "p256dh", "auth", "token"})
	for _, path := range []string{"", "?uid=" + alice, "/" + phone.id, "/" + web.id} {
		_, body := w.get(devicesUser(alice), path)
		for _, s := range secrets {
			if strings.Contains(strings.ToLower(body), strings.ToLower(s)) {
				t.Errorf("the answer to %q has %q in it: %s", path, s, body)
			}
		}
	}
}

// state is what the registry holds.
func (w *devicesWorld) state() [2]uint64 {
	w.t.Helper()
	st, err := w.e.JS.Stream(context.Background(), w.e.RegistryStream())
	if err != nil {
		w.t.Fatal(err)
	}
	info, err := st.Info(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return [2]uint64{info.State.LastSeq, info.State.Msgs}
}

// The answer follows what happens to devices and topics.
func TestDevicesFollow(t *testing.T) {
	w := devicesNew(t)
	ctx := context.Background()
	alice, bob := devicesWord("alice"), devicesWord("bob")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	phoneToken := devicesWord("phone")
	phone := w.add(FCM, phoneToken, alice, "news", "offers", "staff")
	tablet := w.add(APNs, devicesWord("tablet"), alice, "news")
	must(w.e.Unsubscribe(ctx, "offers", phone.id, origin))
	must(w.e.Unsubscribe(ctx, "never", phone.id, origin))
	phone.topics = []string{"news", "staff"}
	w.lists("after leaving a topic", devicesUser(alice), "", phone, tablet)
	w.shows("one device after leaving a topic", devicesUser(alice), phone)
	must(w.e.Subscribe(ctx, "offers", phone.id, origin))
	must(w.e.Unsubscribe(ctx, "news", tablet.id, origin))
	phone.topics, tablet.topics = []string{"news", "offers", "staff"}, nil
	w.lists("after joining it again", devicesUser(alice), "", phone, tablet)
	w.shows("one device that left its only topic", devicesUser(alice), tablet)

	// The phone changes hands.
	_, err := w.e.Register(ctx, FCM, phoneToken, bob, origin)
	must(err)
	w.lists("alice after bob signed in on her phone", devicesUser(alice), "", tablet)
	w.lists("bob after he signed in on alice's phone", devicesUser(bob), "", phone)
	w.refuses("alice asks for the phone that is bob's now", devicesUser(alice), "/"+phone.id, http.StatusForbidden, FCM, "staff")
	w.shows("bob asks for it", devicesUser(bob), phone)

	// It is taken off, through the API.
	if status, body := devicesAsk(t, devicesUser(bob), http.MethodDelete, w.url+devicesPath+"/"+phone.id); status != http.StatusNoContent {
		t.Fatalf("bob takes his phone off: %d %s", status, body)
	}
	w.lists("bob after he took it off", devicesUser(bob), "")
	w.refuses("a device that was taken off", devicesUser(bob), "/"+phone.id, http.StatusNotFound, FCM, "staff")
	w.refuses("a device that never was", devicesUser(alice), "/"+strings.Repeat("0", 32), http.StatusNotFound)
	w.refuses("a guest asks for a device that never was", nil, "/"+strings.Repeat("a", 32), http.StatusNotFound)
	for _, id := range []string{"x", "*", "%3E", strings.ToUpper(tablet.id), tablet.id + "0", tablet.id[:31], "a.%3E", "%20"} {
		w.refuses("the id "+id, devicesUser(alice), "/"+id, http.StatusBadRequest, APNs)
	}
	w.lists("alice in the end", devicesUser(alice), "", tablet)

	// Everything of a person is erased.
	if _, err := w.e.EraseUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	w.lists("alice after she was erased", devicesUser(alice), "")
	w.refuses("her device after she was erased", devicesUser(alice), "/"+tablet.id, http.StatusNotFound)
}

// Another person's devices are shown as far as the rules allow, each asked for by itself.
func TestDevicesOfOthers(t *testing.T) {
	w := devicesNew(t)
	alice, bob, support := devicesWord("alice"), devicesWord("bob"), devicesWord("support")
	var bobs []devicesOne
	for i := range 6 {
		bobs = append(bobs, w.add([]string{FCM, APNs}[i%2], devicesWord("bob-device"), bob, devicesWord("topic"), "news"))
	}
	alices := w.add(FCM, devicesWord("alice-device"), alice, "news")
	some := []devicesOne{bobs[1], bobs[2], bobs[5]}
	service := &caller.Claims{Sub: devicesWord("service"), Kind: "workload"}
	agent := &caller.Claims{Sub: devicesWord("agent"), Kind: "agent", ActOnBehalf: support}
	rule := func(subject, id string, owner any) (bool, error) {
		switch {
		case subject == "Workload "+service.Sub:
			return owner == bob || owner == alice, nil
		case subject == "User "+support || subject == "Agent "+agent.Sub:
			return owner == bob && slices.ContainsFunc(some, func(d devicesOne) bool { return d.id == id }), nil
		case strings.HasPrefix(subject, "Guest"):
			return owner == bob && id == bobs[0].id, nil
		}
		return false, nil
	}
	w.asked.set(rule)
	byBob := "?uid=" + bob
	w.lists("a service asks for bob's", service, byBob, bobs...)
	for _, d := range bobs {
		if !slices.ContainsFunc(w.asked.reqs, func(q rules.Request) bool {
			return q.Resource.ID == d.id && q.Resource.Type == "Device" && q.Action == "manageDevice" && reflect.DeepEqual(q.Resource.Properties, map[string]any{"owner": bob}) && len(q.Resource.Parents) == 0
		}) {
			t.Errorf("the rules weren't asked for manageDevice on %s with its owner", d.id)
		}
	}
	w.lists("a service asks for alice's", service, "?uid="+alice, alices)
	w.lists("a service asks for nobody's", service, "?uid="+devicesWord("nobody"))
	w.lists("somebody who may manage three of bob's", devicesUser(support), byBob, some...)
	w.lists("the same person asks for alice's", devicesUser(support), "?uid="+alice)
	w.lists("somebody who may manage none", devicesUser(alice), byBob)
	w.lists("an agent and whom it acts for may both manage three", agent, byBob, some...)
	w.lists("an agent that acts for somebody who may manage none", &caller.Claims{Sub: agent.Sub, Kind: "agent", ActOnBehalf: alice}, byBob)
	w.lists("an agent that acts for alice has to be allowed too", &caller.Claims{Sub: devicesWord("agent"), Kind: "agent", ActOnBehalf: alice}, "?uid="+alice)
	w.lists("a service with alice's name has to be allowed too", &caller.Claims{Sub: alice, Kind: "workload"}, "?uid="+alice)
	w.lists("an agent with alice's name has to be allowed too", &caller.Claims{Sub: alice, Kind: "agent"}, "?uid="+alice)

	w.shows("a service asks for one of bob's", service, bobs[0])
	w.shows("somebody asks for one that they may manage", devicesUser(support), bobs[2])
	w.shows("a guest whom the rules let", nil, bobs[0])
	w.shows("an agent and whom it acts for may both manage it", agent, bobs[2])
	w.refuses("the same agent acts for somebody who may not", &caller.Claims{Sub: agent.Sub, Kind: "agent", ActOnBehalf: alice}, "/"+bobs[2].id, http.StatusForbidden, bobs[2].topics[0])
	w.refuses("an agent that may not acts for somebody who may", &caller.Claims{Sub: devicesWord("agent"), Kind: "agent", ActOnBehalf: support}, "/"+bobs[2].id, http.StatusForbidden, bobs[2].topics[0])
	for what, claims := range map[string]*caller.Claims{"support": devicesUser(support), "alice": devicesUser(alice), "an anonymous sign-in": {Sub: "x", Anonymous: true},
		"a service with bob's name": {Sub: bob, Kind: "workload"}, "an agent that acts for bob": {Sub: devicesWord("agent"), Kind: "agent", ActOnBehalf: bob}} {
		w.refuses(what+" asks for one that they may not manage", claims, "/"+bobs[3].id, http.StatusForbidden, bobs[3].provider, bobs[3].topics[0])
	}
	w.refuses("a guest asks for one that they may not manage", nil, "/"+bobs[3].id, http.StatusForbidden, bobs[3].provider, bobs[3].topics[0])

	// Nobody is signed in, so there is no list, whatever the rules allow.
	w.asked.set(func(string, string, any) (bool, error) { return true, nil })
	w.refuses("a guest asks for the list", nil, "", http.StatusUnauthorized)
	w.refuses("a guest asks for bob's", nil, byBob, http.StatusUnauthorized, bobs[0].id)
	// One id, and not an empty one: that would be the devices without an owner.
	w.add(FCM, devicesWord("guest-device"), "", "news")
	for _, query := range []string{"?uid=", "?uid", byBob + "&uid=" + alice, "?uid=&uid=" + bob} {
		w.refuses("the query "+query, service, query, http.StatusBadRequest, bobs[0].id)
		w.refuses("a guest with the query "+query, nil, query, http.StatusUnauthorized, bobs[0].id)
	}

	// An answer that is missing isn't a no: the list would be too short, and nobody would see it.
	broken := errors.New("no decision")
	last := slices.MaxFunc(bobs, func(a, b devicesOne) int { return strings.Compare(a.id, b.id) })
	for _, one := range []devicesOne{bobs[0], last} {
		w.asked.set(func(_, id string, _ any) (bool, error) {
			if id == one.id {
				return false, broken
			}
			return true, nil
		})
		w.refuses("the rules can't be asked about one of bob's", service, byBob, http.StatusInternalServerError, bobs[1].id, broken.Error())
		w.refuses("the rules can't be asked about it", service, "/"+one.id, http.StatusInternalServerError, broken.Error())
	}
	w.asked.set(func(string, string, any) (bool, error) {
		return false, fmt.Errorf("%w: no such action", rules.ErrBadInput)
	})
	w.lists("rules that don't know manageDevice", service, byBob)
	w.refuses("one device, with rules that don't know manageDevice", service, "/"+bobs[0].id, http.StatusForbidden, bobs[0].topics[0])
	w.lists("bob himself, with rules that don't know it", devicesUser(bob), "", bobs...)
	w.shows("one of bob's for himself, with rules that don't know it", devicesUser(bob), bobs[0])
}

// The rules engine itself decides, with a ruleset as an app has it.
func TestDevicesRules(t *testing.T) {
	e := setup(t)
	bob := devicesWord("bob")
	w := devicesOn(t, e)
	one, two := w.add(FCM, devicesWord("one"), bob, "news"), w.add(APNs, devicesWord("two"), bob)
	dir := t.TempDir()
	schema, err := os.ReadFile(filepath.Join("testdata", "ruleset", "schema.cedarschema"))
	if err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf("@id(\"team\")\npermit (principal is User, action == Action::\"manageDevice\", resource)\nwhen { principal.roles.contains(\"support\") && resource has owner && resource.owner == User::%q };\n\n@id(\"not-this\")\nforbid (principal, action, resource == Device::%q);\n", bob, two.id)
	if err := errors.Join(os.WriteFile(filepath.Join(dir, "schema.cedarschema"), schema, 0o600), os.WriteFile(filepath.Join(dir, "devices.cedar"), []byte(policy), 0o600)); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	w.url = devicesServe(t, &API{Env: e, Rules: rules.New(rs), Source: "//test", TrustPayloadHeader: true})
	support := &caller.Claims{Sub: devicesWord("support"), Roles: []string{"support"}}
	w.lists("bob's own, one of which the rules forbid", devicesUser(bob), "", one, two)
	w.lists("support asks for bob's", support, "?uid="+bob, one)
	w.lists("somebody else asks for bob's", devicesUser("eve"), "?uid="+bob)
	w.shows("support asks for one of bob's", support, one)
	w.refuses("support asks for the forbidden one", support, "/"+two.id, http.StatusForbidden)
}

// Ids of people can have any characters, and none of them stands for others.
func TestDevicesOddIDs(t *testing.T) {
	w := devicesNew(t)
	word := devicesWord("x")
	uids := []string{word, word + ".y", "*", ">", word + " ü/%2E?&=+", "~2A", word + "*", "https://id.example/" + word, strings.Repeat("é", 64)}
	have := map[string]devicesOne{}
	for i, uid := range uids {
		have[uid] = w.add(FCM, devicesWord(fmt.Sprint("token", i)), uid, fmt.Sprint("topic-", i))
	}
	w.asked.set(func(subject, _ string, _ any) (bool, error) { return subject == "Workload all", nil })
	for _, uid := range append(uids, "?", word+".*", "X"+word) {
		var want []devicesOne
		if d, ok := have[uid]; ok {
			want = append(want, d)
		}
		w.lists(fmt.Sprintf("%q asks", uid), devicesUser(uid), "", want...)
		w.lists(fmt.Sprintf("a service asks for the devices of %q", uid), &caller.Claims{Sub: "all", Kind: "workload"}, "?uid="+url.QueryEscape(uid), want...)
	}
}

// Many devices and topics are all there, and other people's cost nothing.
func TestDevicesMany(t *testing.T) {
	w := devicesNew(t)
	ctx := context.Background()
	many, few := devicesWord("many"), devicesWord("few")
	all := func(n int, f func(i int) error) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make([]error, 16)
		for g := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := g; i < n && errs[g] == nil; i += len(errs) {
					errs[g] = f(i)
				}
			}()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	mine := make([]devicesOne, 500+rand.IntN(60))
	all(len(mine), func(i int) error {
		r, err := w.e.Register(ctx, FCM, fmt.Sprint(many, i), many, origin)
		if err != nil {
			return err
		}
		mine[i] = devicesOne{r.ID, FCM, []string{"news"}}
		return w.e.Subscribe(ctx, "news", r.ID, origin)
	})
	for i := range 2100 + rand.IntN(200) {
		mine[0].topics = append(mine[0].topics, fmt.Sprintf("topic-with-a-longer-name-%d", i))
	}
	all(len(mine[0].topics), func(i int) error { return w.e.Subscribe(ctx, mine[0].topics[i], mine[0].id, origin) })
	w.lists(fmt.Sprintf("%d devices, one in %d topics", len(mine), len(mine[0].topics)), devicesUser(many), "", mine...)
	w.shows(fmt.Sprintf("a device in %d topics", len(mine[0].topics)), devicesUser(many), mine[0])

	one := w.add(APNs, few, few, "news", "topic-with-a-longer-name-7")
	for _, ask := range []func(){
		func() { w.lists("one device among many", devicesUser(few), "", one) },
		func() { w.shows("one device by its id among many", devicesUser(few), one) },
	} {
		before := w.e.JS.Conn().Stats()
		ask()
		after := w.e.JS.Conn().Stats()
		if msgs, size := after.InMsgs-before.InMsgs, after.InBytes-before.InBytes; msgs > 100 || size > 50_000 {
			t.Errorf("for one device in two topics %d messages with %d bytes are read, want few: other devices and topics don't matter", msgs, size)
		}
	}

	// The topics of a device that the rules refuse aren't read: here one with a lot of them.
	reads := func(which ...devicesOne) uint64 {
		w.asked.set(func(_, id string, _ any) (bool, error) {
			return slices.ContainsFunc(which, func(d devicesOne) bool { return d.id == id }), nil
		})
		before := w.e.JS.Conn().Stats().InBytes
		w.lists(fmt.Sprintf("somebody who may manage %d of the many devices", len(which)), devicesUser(few), "?uid="+many, which...)
		return w.e.JS.Conn().Stats().InBytes - before
	}
	if without, with := reads(mine[1]), reads(mine[1], mine[0]); without+400_000 > with {
		t.Errorf("%d bytes are read without the device in %d topics and %d with it, want far fewer without it", without, len(mine[0].topics), with)
	}
}

// devicesHook runs f before each thing that is asked of the store, with its number. An error is the store's answer.
type devicesHook struct {
	n atomic.Int64
	f func(n int64) error
}

func (h *devicesHook) next() error { return h.f(h.n.Add(1)) }

type devicesJS struct {
	jetstream.JetStream
	h *devicesHook
}

func (j devicesJS) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	if err := j.h.next(); err != nil {
		return nil, err
	}
	s, err := j.JetStream.Stream(ctx, name)
	return devicesStream{s, j.h}, err
}

func (j devicesJS) OrderedConsumer(ctx context.Context, stream string, cfg jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	if err := j.h.next(); err != nil {
		return nil, err
	}
	return j.JetStream.OrderedConsumer(ctx, stream, cfg)
}

func (j devicesJS) CreateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := j.h.next(); err != nil {
		return nil, err
	}
	return j.JetStream.CreateConsumer(ctx, stream, cfg)
}

func (j devicesJS) CreateOrUpdateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := j.h.next(); err != nil {
		return nil, err
	}
	return j.JetStream.CreateOrUpdateConsumer(ctx, stream, cfg)
}

type devicesStream struct {
	jetstream.Stream
	h *devicesHook
}

func (s devicesStream) Info(ctx context.Context, opts ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.Info(ctx, opts...)
}

func (s devicesStream) GetLastMsgForSubject(ctx context.Context, subj string) (*jetstream.RawStreamMsg, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.GetLastMsgForSubject(ctx, subj)
}

func (s devicesStream) GetMsg(ctx context.Context, seq uint64, opts ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.GetMsg(ctx, seq, opts...)
}

func (s devicesStream) OrderedConsumer(ctx context.Context, cfg jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.OrderedConsumer(ctx, cfg)
}

func (s devicesStream) CreateConsumer(ctx context.Context, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.CreateConsumer(ctx, cfg)
}

func (s devicesStream) CreateOrUpdateConsumer(ctx context.Context, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if err := s.h.next(); err != nil {
		return nil, err
	}
	return s.Stream.CreateOrUpdateConsumer(ctx, cfg)
}

// What happens while somebody asks never makes another device disappear, and what the store can't say is an error.
func TestDevicesMeanwhile(t *testing.T) {
	w := devicesNew(t)
	ctx := context.Background()
	const most = 60
	w.asked.set(func(subject, _ string, _ any) (bool, error) { return subject == "Workload s", nil })
	service := &caller.Claims{Sub: "s", Kind: "workload"}
	for _, what := range []string{"broken", "taken off", "changes hands", "broken, for a service", "taken off, for a service", "changes hands, for a service"} {
		what, others := strings.CutSuffix(what, ", for a service")
		done := false
		for n := int64(1); n <= most && !done && !t.Failed(); n++ {
			alice, bob := devicesWord("alice"), devicesWord("bob")
			var mine []devicesOne
			for range 3 {
				mine = append(mine, w.add(FCM, devicesWord("token"), alice, "news", "offers"))
			}
			slices.SortFunc(mine, func(a, b devicesOne) int { return strings.Compare(a.id, b.id) })
			token := devicesWord("moves")
			moves := w.add(FCM, token, alice, "news")
			hook := &devicesHook{}
			hit := false
			hook.f = func(i int64) error {
				if i < n || what != "broken" && i > n {
					return nil
				}
				hit = true
				switch what {
				case "broken":
					return errors.New("the store is gone")
				case "taken off":
					return w.e.Unregister(ctx, moves.id, origin)
				}
				_, err := w.e.Register(ctx, FCM, token, bob, origin)
				return err
			}
			e := w.e
			e.JS = devicesJS{w.e.JS, hook}
			address := devicesServe(t, &API{Env: e, Rules: w.asked, Source: "//test", TrustPayloadHeader: true}) + devicesPath
			claims := devicesUser(alice)
			if others {
				claims, address = service, address+"?uid="+alice
			}
			status, body := devicesAsk(t, claims, http.MethodGet, address)
			done = !hit
			about := fmt.Sprintf("%s before the store is asked for the %dth time, by %s", what, n, claims.Sub)
			switch {
			case done:
				devicesAre(t, about, status, body, append(slices.Clone(mine), moves)...)
			case what == "broken":
				if status != http.StatusInternalServerError || strings.Contains(body, mine[0].id) {
					t.Errorf("%s: %d %s, want 500 and no list", about, status, body)
				}
			default:
				var got struct {
					Devices []struct{ ID string }
				}
				if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK {
					t.Errorf("%s: %d %s, want 200", about, status, body)
				}
				var others []devicesOne
				for _, d := range got.Devices {
					if d.ID == moves.id {
						others = append(others, moves)
					}
				}
				if len(others) == 1 { // it was still there when its turn came
					devicesAre(t, about, status, body, append(others, mine...)...)
				} else {
					devicesAre(t, about, status, body, mine...)
				}
			}
		}
	}
	// One device by its id: the store fails at one step, and it isn't shown without its topics.
	carol := devicesWord("carol")
	hers := w.add(FCM, devicesWord("token"), carol, "news", "offers")
	for _, claims := range []*caller.Claims{devicesUser(carol), service} {
		done := false
		for n := int64(1); n <= most && !done && !t.Failed(); n++ {
			hook, hit := &devicesHook{}, false
			hook.f = func(i int64) error {
				if i < n {
					return nil
				}
				hit = true
				return errors.New("the store is gone")
			}
			e := w.e
			e.JS = devicesJS{w.e.JS, hook}
			status, body := devicesAsk(t, claims, http.MethodGet, devicesServe(t, &API{Env: e, Rules: w.asked, Source: "//test", TrustPayloadHeader: true})+devicesPath+"/"+hers.id)
			if done = !hit; done {
				devicesSame(t, "one device, and nothing fails", status, body, hers.json())
			} else if status != http.StatusInternalServerError || strings.Contains(body, "topics") {
				t.Errorf("the store fails from the %dth step on, for one device: %d %s, want 500", n, status, body)
			}
		}
	}

	// A link that is still there after its device went to somebody else, or away, shows nothing.
	alice, bob := devicesWord("alice"), devicesWord("bob")
	stays := w.add(APNs, devicesWord("stays"), alice, "news")
	moved, gone := w.add(FCM, devicesWord("moved"), bob, "staff"), w.add(FCM, devicesWord("gone"), bob, "staff")
	if err := w.e.Unregister(ctx, gone.id, origin); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{moved.id, gone.id} {
		subj := "fb.demo.dev.messaging.user." + alice + "." + id
		ev, err := event.New(event.TokenRegistered, "messaging.user."+alice+"."+id, origin, Membership{TokenID: id, UID: alice})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(ev)
		msg := nats.NewMsg(subj)
		msg.Data = b
		msg.Header.Set(nats.MsgIdHdr, ev.ID)
		if _, err := w.e.JS.PublishMsg(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	w.asked.set(func(string, string, any) (bool, error) { return true, nil })
	w.lists("alice, with links to devices that aren't hers", devicesUser(alice), "", stays)
	w.lists("a service asks for alice's then", &caller.Claims{Sub: "s", Kind: "workload"}, "?uid="+alice, stays)

	// The store is gone altogether.
	nc, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev"}
	if err := e.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	x := devicesOn(t, e)
	x.lists("a new project", devicesUser(alice), "")
	nc.Close()
	x.refuses("the store is gone", devicesUser(alice), "", http.StatusInternalServerError)
	x.refuses("the store is gone, one device", devicesUser(alice), "/"+stays.id, http.StatusInternalServerError)
}

type devicesLive map[string]caller.LiveUser

func (l devicesLive) Lookup(uid string) (caller.LiveUser, bool) { u, ok := l[uid]; return u, ok }

// devicesTokens are the tokens that are good, with their claims.
type devicesTokens map[string]caller.Claims

func (d devicesTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	c, ok := d[token]
	if !ok {
		return nil, errors.New("no such token")
	}
	return json.Marshal(c)
}

type devicesNoApp struct{}

func (devicesNoApp) VerifyApp(context.Context, string) (string, error) {
	return "", errors.New("no app")
}

// Who is asking is found out as for the calls that were there before.
func TestDevicesCaller(t *testing.T) {
	w := devicesNew(t)
	blocked := devicesWord("blocked")
	d := w.add(FCM, devicesWord("token"), blocked, "news")
	w.lists("before", devicesUser(blocked), "", d)
	plain := API{Env: w.e, Rules: w.asked, Source: "//test", TrustPayloadHeader: true}
	live, app := plain, plain
	live.Live = devicesLive{blocked: {Disabled: true}}
	app.AppCheck, app.RequireAppCheck = devicesNoApp{}, true
	nobody := plain
	nobody.TrustPayloadHeader = false
	for what, a := range map[string]API{"somebody who is blocked": live, "an app without App Check": app} {
		address := devicesServe(t, &a) + devicesPath
		want, _ := devicesAsk(t, devicesUser(blocked), http.MethodDelete, address+"/"+d.id)
		for _, path := range []string{"", "?uid=" + blocked, "/" + d.id} {
			if got, body := devicesAsk(t, devicesUser(blocked), http.MethodGet, address+path); got != want || got < 400 || strings.Contains(body, d.id) {
				t.Errorf("%s gets %d %s for %q, and %d for taking it off, want the same", what, got, body, path, want)
			}
		}
	}
	// A header that isn't to be trusted makes nobody of whoever sends it, and a device of somebody's isn't for guests.
	address := devicesServe(t, &nobody) + devicesPath
	for path, want := range map[string]int{"": http.StatusUnauthorized, "?uid=" + blocked: http.StatusUnauthorized, "/" + d.id: http.StatusForbidden} {
		if status, body := devicesAsk(t, devicesUser(blocked), http.MethodGet, address+path); status != want || strings.Contains(body, d.id) {
			t.Errorf("a header that isn't to be trusted, for %q: %d %s, want %d", path, status, body, want)
		}
	}

	// In production the token is checked, and the header counts for nothing.
	checked := plain
	checked.TrustPayloadHeader = rand.IntN(2) == 0
	good, eves := devicesWord("good"), devicesWord("eves")
	checked.Verifier = devicesTokens{good: {Sub: blocked}, eves: {Sub: "eve"}}
	address = devicesServe(t, &checked) + devicesPath
	bearer := func(token, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, address+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(devicesUser(blocked))
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ = io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for _, path := range []string{"", "?uid=" + blocked} {
		status, body := bearer(good, path)
		devicesAre(t, "with a good token, for "+path, status, body, d)
	}
	status, body := bearer(good, "/"+d.id)
	devicesSame(t, "with a good token, for one device", status, body, d.json())
	for _, c := range []struct {
		token, path string
		want        int
	}{
		{"", "", 401}, {"", "?uid=" + blocked, 401}, {"", "/" + d.id, 403},
		{"wrong", "", 401}, {"wrong", "?uid=" + blocked, 401}, {"wrong", "/" + d.id, 401}, {eves, "/" + d.id, 403},
	} {
		if status, body := bearer(c.token, c.path); status != c.want || strings.Contains(body, d.id) {
			t.Errorf("with the token %q and the owner's header, for %q: %d %s, want %d", c.token, c.path, status, body, c.want)
		}
	}
	status, body = bearer(eves, "?uid="+blocked)
	devicesAre(t, "with somebody else's token", status, body)

	// The rules see the roles that somebody has now, not those of the token.
	seen := &devicesRules{}
	now := plain
	now.Rules = seen
	now.Live = devicesLive{"helper": {Roles: []string{"support"}}, "left": {}}
	seen.set(func(string, string, any) (bool, error) { return true, nil })
	address = devicesServe(t, &now) + devicesPath
	for _, path := range []string{"?uid=" + blocked, "/" + d.id} {
		for uid, want := range map[string][]string{"helper": {"support"}, "left": {}} {
			seen.set(seen.may)
			devicesAsk(t, &caller.Claims{Sub: uid, Roles: []string{"old"}}, http.MethodGet, address+path)
			if seen.count() != 1 {
				t.Errorf("%s asks for %q: the rules are asked %d times, want once", uid, path, seen.count())
				continue
			}
			if got := fmt.Sprint(seen.reqs[0].Subject.Properties["roles"]); got != fmt.Sprint(want) {
				t.Errorf("%s asks for %q: the rules see the roles %s, want %v", uid, path, got, want)
			}
		}
	}
}

// docs/messaging.md has the calls beside the others.
func TestDevicesDocs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "messaging.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, api, _ := strings.Cut(string(b), "\n## HTTP API\n")
	api, _, _ = strings.Cut(api, "\n## ")
	rows := map[string]string{}
	for l := range strings.Lines(api) {
		if cells := strings.Split(strings.TrimSpace(l), "|"); len(cells) >= 4 && cells[0] == "" && cells[len(cells)-1] == "" {
			rows[strings.TrimSpace(cells[1])] = strings.TrimSpace(strings.Join(cells[2:len(cells)-1], "|"))
		}
	}
	list, one := false, false
	for call, needs := range rows {
		if strings.Count(call, "`")%2 != 0 || needs == "" {
			continue
		}
		if strings.HasPrefix(call, "`GET /v1/messaging/devices") && !strings.HasPrefix(call, "`GET /v1/messaging/devices/") {
			list = true
		}
		if strings.HasPrefix(call, "`GET /v1/messaging/devices/{id}`") && strings.Contains(needs, "manageDevice") {
			one = true
		}
	}
	if !list || !one {
		t.Errorf("docs/messaging.md, under \"HTTP API\", has a row in its table for `GET /v1/messaging/devices`: %v, and one for `GET /v1/messaging/devices/{id}` that names manageDevice: %v, want both", list, one)
	}
	if !strings.Contains(api, "?uid=") {
		t.Error("docs/messaging.md, under \"HTTP API\", doesn't say what ?uid= does")
	}
	shown := false
	for i, part := range strings.Split(api, "```") {
		lang, sample, _ := strings.Cut(part, "\n")
		var got struct {
			Devices []struct {
				ID, Provider string
				Topics       []string
			}
		}
		if i%2 == 1 && strings.HasPrefix(lang, "json") && json.Unmarshal([]byte(sample), &got) == nil && len(got.Devices) > 0 {
			d := got.Devices[0]
			shown = shown || d.ID != "" && slices.Contains([]string{FCM, APNs, WebPush}, d.Provider) && len(d.Topics) > 0
		}
	}
	if !shown {
		t.Error("docs/messaging.md, under \"HTTP API\", shows no answer as JSON that has devices with their id, provider and topics")
	}
}

// The demo: Alice's settings page asks which devices she has, and what they get.
func TestDevicesDemo(t *testing.T) {
	w := devicesNew(t)
	w.add(FCM, "alices-phone", "alice", "news", "offers")
	w.add(APNs, "alices-tablet", "alice", "news")
	w.add(FCM, "bobs-phone", "bob", "offers")
	show := func(who string, claims *caller.Claims, path string) (int, string) {
		status, body := w.get(claims, path)
		fmt.Printf("%s asks: GET %s%s\n%d %s\n", who, devicesPath, path, status, strings.TrimSpace(body))
		return status, body
	}
	id := func(token string) string { return TokenID(FCM, token) }
	status, body := show("Alice", devicesUser("alice"), "")
	devicesAre(t, "Alice's devices", status, body, devicesOne{id("alices-phone"), FCM, []string{"news", "offers"}}, devicesOne{TokenID(APNs, "alices-tablet"), APNs, []string{"news"}})
	if status, _ = show("Alice", devicesUser("alice"), "/"+id("bobs-phone")); status != http.StatusForbidden {
		t.Errorf("Alice asks for Bob's phone: %d, want 403", status)
	}
	if status, _ = show("Somebody who isn't signed in", nil, ""); status != http.StatusUnauthorized {
		t.Errorf("a guest asks for the list: %d, want 401", status)
	}
}
