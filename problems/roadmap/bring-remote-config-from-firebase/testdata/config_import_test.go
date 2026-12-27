package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/config"
)

// These tests run the program itself: this test binary, which is flyerbase when it is
// started with importConfigEnv.
const importConfigEnv = "FLYERBASE_TEST_IMPORT_CONFIG"

func init() {
	if os.Getenv(importConfigEnv) != "" {
		_ = os.Unsetenv(importConfigEnv)
		main()
		os.Exit(0)
	}
}

type importConfigRun struct {
	stdout, stderr string
	exit           int
}

// importConfig runs flyerbase config import on a template. No NATS is there for it.
func importConfig(t *testing.T, template string) importConfigRun {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, importConfigWord("template-")+".json")
	if err := os.WriteFile(file, []byte(template), 0o644); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "config", "import", file)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), importConfigEnv+"=1", "FLYERBASE_NATS_URL=nats://127.0.0.1:1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
		t.Fatal(err)
	}
	r := importConfigRun{stdout: stdout.String(), stderr: stderr.String(), exit: cmd.ProcessState.ExitCode()}
	if r.exit == 0 {
		importConfigAgain(t, file, r.stdout)
	}
	return r
}

// importConfigAgain runs the same once more, in this process, so that a coverage profile
// shows which lines of the command the tests run. It has to print the same.
func importConfigAgain(t *testing.T, file, want string) {
	t.Helper()
	t.Setenv("FLYERBASE_NATS_URL", "nats://127.0.0.1:1")
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	out, errs := open("stdout"), open("stderr")
	args, stdout, stderr := os.Args, os.Stdout, os.Stderr
	func() {
		defer func() {
			os.Args, os.Stdout, os.Stderr = args, stdout, stderr
			_ = recover() // the testing package makes os.Exit(0) panic here
			_, _ = out.Close(), errs.Close()
		}()
		os.Args, os.Stdout, os.Stderr = []string{"flyerbase", "config", "import", file}, out, errs
		main()
	}()
	if again, err := os.ReadFile(out.Name()); err != nil || string(again) != want {
		t.Errorf("a second time, it prints\n%s, and the first time\n%s: %v", again, want, err)
	}
}

// importConfigWord makes up a word, another one at each call.
func importConfigWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz"
	b := []byte(begin)
	for range 6 + rand.IntN(6) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

// Firebase's template, as firebase remoteconfig:get saves it.
type (
	importConfigTemplate struct {
		Conditions      []importConfigCondition          `json:"conditions,omitempty"`
		Parameters      map[string]importConfigParameter `json:"parameters,omitempty"`
		ParameterGroups map[string]importConfigGroup     `json:"parameterGroups,omitempty"`
		Version         map[string]any                   `json:"version,omitempty"`
	}
	importConfigCondition struct {
		Name       string `json:"name"`
		Expression string `json:"expression"`
		TagColor   string `json:"tagColor,omitempty"`
	}
	importConfigGroup struct {
		Description string                           `json:"description,omitempty"`
		Parameters  map[string]importConfigParameter `json:"parameters"`
	}
	importConfigParameter struct {
		DefaultValue      map[string]any            `json:"defaultValue,omitempty"`
		ConditionalValues map[string]map[string]any `json:"conditionalValues,omitempty"`
		Description       string                    `json:"description,omitempty"`
		ValueType         string                    `json:"valueType,omitempty"`
	}
)

func importConfigValue(s string) map[string]any { return map[string]any{"value": s} }

func (p importConfigTemplate) String() string {
	b, _ := json.MarshalIndent(p, "", "  ")
	return string(b)
}

// importConfigFlags imports a template, and wants a flag set that publish takes.
func importConfigFlags(t *testing.T, template importConfigTemplate) (*importConfigFlagd, string) {
	t.Helper()
	template.Version = map[string]any{"versionNumber": fmt.Sprint(1 + rand.IntN(500)), "updateUser": map[string]any{"email": "ana@example.com"}}
	r := importConfig(t, template.String())
	if r.exit != 0 {
		t.Fatalf("flyerbase config import exits with %d: %s\n%s", r.exit, r.stderr, template)
	}
	set, err := config.Parse([]byte(r.stdout))
	if err != nil {
		t.Fatalf("flyerbase config publish doesn't take what the import printed: %v\n%s", err, r.stdout)
	}
	return newImportConfigFlagd(t, set, r.stdout), r.stderr
}

// newImportConfigFlagd wants what flagd's schema asks of a flag set, beyond what publish looks at.
func newImportConfigFlagd(t *testing.T, set *config.FlagSet, printed string) *importConfigFlagd {
	t.Helper()
	for key, flag := range set.Flags {
		var kind reflect.Type
		for name, raw := range flag.Variants {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil || v == nil {
				t.Fatalf("flag %s: flagd has no type for the value of %q: %s\n%s", key, name, raw, printed)
			}
			if kind == nil {
				kind = reflect.TypeOf(v)
			}
			if kind != reflect.TypeOf(v) {
				t.Fatalf("flag %s has values of two types, %v and %v:\n%s", key, kind, reflect.TypeOf(v), printed)
			}
		}
		if len(flag.Targeting) > 0 {
			var rule map[string]any
			if err := json.Unmarshal(flag.Targeting, &rule); err != nil || rule == nil {
				t.Fatalf("flag %s: flagd takes an object as targeting, and not %s", key, flag.Targeting)
			}
		}
	}
	var is struct {
		Flags map[string]map[string]any `json:"flags"`
	}
	if err := json.Unmarshal([]byte(printed), &is); err != nil {
		t.Fatal(err)
	}
	for key, flag := range is.Flags {
		if v, there := flag["defaultVariant"]; there && v != nil && set.Flags[key].DefaultVariant == "" {
			t.Fatalf("flag %s: flagd takes no empty name as defaultVariant, only none at all:\n%s", key, printed)
		}
	}
	return &importConfigFlagd{t: t, set: set, printed: printed, targeting: map[string]any{}, hashes: map[string]uint32{}}
}

// importConfigFlagd evaluates a flag set as flagd does, for the JSON Logic that such a set
// could need.
type importConfigFlagd struct {
	t         *testing.T
	set       *config.FlagSet
	printed   string
	targeting map[string]any
	hashes    map[string]uint32 // of who asks, as that comes again in every flag
}

// importConfigNone is what a client gets that has to take the app's own default.
const importConfigNone = "the app's own default"

// value is what a user gets for a flag.
func (f *importConfigFlagd) value(key, user string) any {
	f.t.Helper()
	flag, ok := f.set.Flags[key]
	if !ok {
		f.t.Fatalf("there is no flag %s:\n%s", key, f.printed)
	}
	if flag.State != "ENABLED" {
		f.t.Fatalf("flag %s is %s:\n%s", key, flag.State, f.printed)
	}
	variant := flag.DefaultVariant
	if len(flag.Targeting) > 0 && string(flag.Targeting) != "{}" {
		rule, ok := f.targeting[key]
		if !ok {
			if err := json.Unmarshal(flag.Targeting, &rule); err != nil {
				f.t.Fatal(err)
			}
			f.targeting[key] = rule
		}
		// What else an app says about its user, and when it asks, must not matter.
		about := map[string]any{"targetingKey": user, importConfigWord(""): rand.IntN(100),
			"$flagd": map[string]any{"flagKey": key, "timestamp": float64(1.8e9 + rand.IntN(1e8))}}
		switch v := f.eval(rule, about).(type) {
		case nil:
		case string:
			if variant = v; v == "" {
				f.t.Fatalf("the targeting of %s gives an empty name, which is no variant, and not null:\n%s", key, f.printed)
			}
		case bool:
			variant = strconv.FormatBool(v)
		default:
			f.t.Fatalf("the targeting of %s gives %v, want the name of a variant:\n%s", key, v, f.printed)
		}
	}
	if variant == "" {
		return importConfigNone
	}
	raw, ok := flag.Variants[variant]
	if !ok {
		f.t.Fatalf("the targeting of %s gives %q, which is no variant:\n%s", key, variant, f.printed)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

func importConfigTruthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	}
	return true
}

func importConfigNumber(v any) float64 {
	switch v := v.(type) {
	case float64:
		return v
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	case bool:
		if v {
			return 1
		}
		return 0
	}
	return math.NaN()
}

func (f *importConfigFlagd) eval(rule any, about map[string]any) any {
	if list, ok := rule.([]any); ok {
		out := make([]any, len(list))
		for i, r := range list {
			out[i] = f.eval(r, about)
		}
		return out
	}
	m, ok := rule.(map[string]any)
	if !ok || len(m) != 1 {
		return rule
	}
	var op string
	var raw any
	for op = range m {
		raw = m[op]
	}
	if op == "$ref" {
		name, _ := raw.(string)
		shared, ok := f.targeting["$ref "+name]
		if !ok {
			if err := json.Unmarshal(f.set.Evaluators[name], &shared); err != nil {
				f.t.Fatalf("no $evaluators has the name %v:\n%s", raw, f.printed)
			}
			f.targeting["$ref "+name] = shared
		}
		return f.eval(shared, about)
	}
	args, ok := raw.([]any)
	if !ok {
		args = []any{raw}
	}
	arg := func(i int) any {
		if i < len(args) {
			return f.eval(args[i], about)
		}
		return nil
	}
	switch op {
	case "if", "?:":
		for i := 0; i+1 < len(args); i += 2 {
			if importConfigTruthy(arg(i)) {
				return arg(i + 1)
			}
		}
		if len(args)%2 == 1 {
			return arg(len(args) - 1)
		}
		return nil
	case "and", "or":
		var v any
		for i := range args {
			if v = arg(i); importConfigTruthy(v) == (op == "or") {
				break
			}
		}
		return v
	case "!":
		return !importConfigTruthy(arg(0))
	case "!!":
		return importConfigTruthy(arg(0))
	case "==", "===", "!=", "!==":
		a, b := arg(0), arg(1)
		same := reflect.DeepEqual(a, b)
		if !same && len(op) == 2 && a != nil && b != nil && reflect.TypeOf(a) != reflect.TypeOf(b) {
			same = importConfigNumber(a) == importConfigNumber(b)
		}
		return same == (op[0] == '=')
	case "<", "<=", ">", ">=":
		less := func(a, b any) bool {
			x, y := importConfigNumber(a), importConfigNumber(b)
			switch op {
			case "<":
				return x < y
			case "<=":
				return x <= y
			case ">":
				return x > y
			}
			return x >= y
		}
		if len(args) == 3 {
			return less(arg(0), arg(1)) && less(arg(1), arg(2))
		}
		return less(arg(0), arg(1))
	case "+", "*", "-", "/", "%":
		v := importConfigNumber(arg(0))
		if op == "-" && len(args) == 1 {
			return -v
		}
		for i := range args[1:] {
			switch w := importConfigNumber(arg(i + 1)); op {
			case "+":
				v += w
			case "*":
				v *= w
			case "-":
				v -= w
			case "/":
				v /= w
			default:
				v = math.Mod(v, w)
			}
		}
		return v
	case "cat":
		var b strings.Builder
		for i := range args {
			if v := arg(i); v != nil {
				_, _ = fmt.Fprint(&b, v)
			}
		}
		return b.String()
	case "in":
		switch in := arg(1).(type) {
		case string:
			s, ok := arg(0).(string)
			return ok && strings.Contains(in, s)
		case []any:
			a := arg(0)
			return slices.ContainsFunc(in, func(v any) bool { return reflect.DeepEqual(a, v) })
		}
		return false
	case "var":
		var v any = about
		for name := range strings.SplitSeq(fmt.Sprint(arg(0)), ".") {
			in, _ := v.(map[string]any)
			v = in[name]
		}
		if v == nil {
			return arg(1)
		}
		return v
	case "fractional":
		return f.fractional(args, about)
	}
	f.t.Fatalf("these tests don't know flagd's operation %q:\n%s", op, f.printed)
	return nil
}

// fractional is flagd's own operation: a hash of who asks picks one of the weighted variants.
func (f *importConfigFlagd) fractional(args []any, about map[string]any) any {
	if len(args) == 0 {
		f.t.Fatalf("fractional without anything:\n%s", f.printed)
	}
	var by any
	parts := args
	if first := f.eval(args[0], about); reflect.ValueOf(first).Kind() == reflect.Slice {
		flagd := about["$flagd"].(map[string]any)
		by = []any{flagd["flagKey"], about["targetingKey"]}
	} else {
		by, parts = first, args[1:]
	}
	if _, ok := by.(string); !ok && len(parts) < len(args) {
		f.t.Fatalf("flagd's fractional goes by a text, and not by %v:\n%s", by, f.printed)
	}
	if by == nil || len(parts) == 0 {
		f.t.Fatalf("fractional has nothing to go by, or nothing to choose from: %v\n%s", args, f.printed)
	}
	names, ends, total := []any{}, []uint64{}, uint64(0)
	for _, p := range parts {
		pair, ok := f.eval(p, about).([]any)
		if !ok || len(pair) == 0 || len(pair) > 2 {
			f.t.Fatalf("fractional can't choose %v:\n%s", p, f.printed)
		}
		if _, ok := pair[0].(string); !ok {
			f.t.Fatalf("flagd's fractional chooses between texts, and not %v:\n%s", pair[0], f.printed)
		}
		weight := 1.0
		if len(pair) == 2 {
			weight, ok = pair[1].(float64)
			if !ok || weight != math.Trunc(weight) || weight < 0 || weight > math.MaxInt32 {
				f.t.Fatalf("flagd takes whole numbers from 0 as weights, and not %v:\n%s", pair[1], f.printed)
			}
		}
		total += uint64(weight)
		names, ends = append(names, pair[0]), append(ends, total)
	}
	if total > math.MaxInt32 {
		f.t.Fatalf("flagd's weights add up to %d at most, and not to %d:\n%s", math.MaxInt32, total, f.printed)
	}
	who, text := by.(string)
	hash, known := f.hashes[who]
	if !text || !known {
		key, _ := json.Marshal(by)
		if hash = importConfigMurmur3(key); text {
			f.hashes[who] = hash
		}
	}
	bucket := uint64(hash) * total >> 32
	for i, end := range ends {
		if bucket < end {
			return names[i]
		}
	}
	return nil
}

func importConfigMurmur3(b []byte) uint32 {
	h, n := uint32(0), uint32(len(b))
	mix := func(k uint32) uint32 { return bits.RotateLeft32(k*0xcc9e2d51, 15) * 0x1b873593 }
	for ; len(b) >= 4; b = b[4:] {
		h = bits.RotateLeft32(h^mix(binary.LittleEndian.Uint32(b)), 13)*5 + 0xe6546b64
	}
	if len(b) > 0 {
		var last [4]byte
		copy(last[:], b)
		h ^= mix(binary.LittleEndian.Uint32(last[:]))
	}
	h ^= n
	h = (h ^ h>>16) * 0x85ebca6b
	h = (h ^ h>>13) * 0xc2b2ae35
	return h ^ h>>16
}

// importConfigUsers is enough people to count shares of them.
func importConfigUsers() []string {
	users := make([]string, 12000)
	begin := importConfigWord("")
	for i := range users {
		users[i] = fmt.Sprintf("%s-%d", begin, i)
		if i%2 == 0 {
			users[i] = strconv.FormatUint(rand.Uint64(), 36)
		}
	}
	return users
}

// importConfigShare wants about this share of the users in a group.
func importConfigShare(t *testing.T, what string, in []bool, share float64) {
	t.Helper()
	n := 0
	for _, yes := range in {
		if yes {
			n++
		}
	}
	total := float64(len(in))
	// Six standard deviations: once in some hundred million runs, chance alone is further off.
	if off := 6*math.Sqrt(share*(1-share)/total) + 1/total; math.Abs(float64(n)/total-share) > off {
		t.Errorf("%s: %d of %d users, want about %.3f%%", what, n, len(in), 100*share)
	}
}

// importConfigGroups is conditions on percentages, and whom of the users each one takes in, as
// a flag of its own shows it.
type importConfigGroups struct {
	conditions []importConfigCondition
	in         map[string][]bool // by expression
}

func (g *importConfigGroups) add(expression string) importConfigCondition {
	c := importConfigCondition{Name: importConfigWord("Group ") + " " + importConfigWord(""), Expression: expression, TagColor: "BLUE"}
	g.conditions = append(g.conditions, c)
	return c
}

// probes is a parameter for each condition, with nothing but that one.
func (g *importConfigGroups) probes() map[string]importConfigParameter {
	out := map[string]importConfigParameter{}
	for i, c := range g.conditions {
		out[fmt.Sprintf("probe_%d", i)] = importConfigParameter{DefaultValue: importConfigValue("out"),
			ConditionalValues: map[string]map[string]any{c.Name: importConfigValue("in")}}
	}
	return out
}

func (g *importConfigGroups) read(flagd *importConfigFlagd, users []string) {
	g.in = map[string][]bool{}
	for i, c := range g.conditions {
		in := make([]bool, len(users))
		for j, u := range users {
			switch v := flagd.value(fmt.Sprintf("probe_%d", i), u); v {
			case "in":
				in[j] = true
			case "out":
			default:
				flagd.t.Fatalf("a parameter with the values in and out gives %v", v)
			}
		}
		g.in[c.Expression] = in
	}
}

// importConfigSilent wants no word of a template that came over whole.
func importConfigSilent(t *testing.T, said string) {
	t.Helper()
	if said != "" {
		t.Errorf("nothing is lost, and still the command says:\n%s", said)
	}
}

// Every parameter becomes a flag of its own type, with its own default.
func TestImportConfigKeepsEveryParameter(t *testing.T) {
	number := float64(rand.IntN(1e6))
	word, inside := importConfigWord("Text "), importConfigWord("")
	kinds := []struct {
		kind, value string
		want        any
	}{
		{"STRING", word + "\n\"é\" <b>", word + "\n\"é\" <b>"},
		{"STRING", "", ""},
		{"STRING", "true", "true"},
		{"STRING", fmt.Sprint(number), fmt.Sprint(number)},
		{"", "12", "12"}, // without a type, it is text
		{"PARAMETER_VALUE_TYPE_UNSPECIFIED", "false", "false"},
		{"BOOLEAN", "true", true},
		{"BOOLEAN", "false", false},
		{"NUMBER", strconv.FormatFloat(number, 'f', -1, 64), number},
		{"NUMBER", "0", 0.0},
		{"NUMBER", strconv.FormatFloat(-number-0.25, 'f', -1, 64), -number - 0.25},
		{"JSON", `{"` + inside + `": [1, "two", {"three": null}], "on": true}`, map[string]any{inside: []any{1.0, "two", map[string]any{"three": nil}}, "on": true}},
		{"JSON", `{}`, map[string]any{}},
	}
	template := importConfigTemplate{Parameters: map[string]importConfigParameter{}, ParameterGroups: map[string]importConfigGroup{}}
	want := map[string]any{}
	groups := []string{"", importConfigWord("Group "), importConfigWord("Ünique ")}
	for i := range 3 * len(kinds) {
		k, name := kinds[i%len(kinds)], importConfigWord([]string{"p_", "P", "_"}[rand.IntN(3)])
		p := importConfigParameter{DefaultValue: importConfigValue(k.value), ValueType: k.kind, Description: importConfigWord("What it is ")}
		want[name] = k.want
		g := groups[i/len(kinds)]
		if g == "" {
			template.Parameters[name] = p
			continue
		}
		if template.ParameterGroups[g].Parameters == nil {
			template.ParameterGroups[g] = importConfigGroup{Description: "Some", Parameters: map[string]importConfigParameter{}}
		}
		template.ParameterGroups[g].Parameters[name] = p
	}
	// The app's own default has no value here, so the flag has none either.
	own := importConfigWord("own")
	template.Parameters[own] = importConfigParameter{DefaultValue: map[string]any{"useInAppDefault": true}, ValueType: "NUMBER"}
	want[own] = importConfigNone

	flagd, said := importConfigFlags(t, template)
	importConfigSilent(t, said)
	for name, v := range want {
		if got := flagd.value(name, importConfigWord("")); !reflect.DeepEqual(got, v) {
			t.Errorf("flag %s is %#v, want %#v", name, got, v)
		}
	}
	if variant := flagd.set.Flags[own].DefaultVariant; variant != "" {
		t.Errorf("%s leaves its default to the app, and its flag has the defaultVariant %q", own, variant)
	}
	if len(flagd.set.Flags) != len(want) {
		t.Errorf("%d flags for %d parameters:\n%s", len(flagd.set.Flags), len(want), flagd.printed)
	}

	// All of them can be in groups.
	template.Parameters = nil
	flagd, _ = importConfigFlags(t, template)
	if len(flagd.set.Flags) != 2*len(kinds) {
		t.Errorf("%d flags for %d parameters in groups:\n%s", len(flagd.set.Flags), 2*len(kinds), flagd.printed)
	}
}

// A condition on a percentage takes in about that share of the users, the same ones in
// every flag. Another seed takes in others.
func TestImportConfigPercentages(t *testing.T) {
	users := importConfigUsers()
	g := &importConfigGroups{}
	pct := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	low, high := float64(12+rand.IntN(20)), float64(45+rand.IntN(30))+0.5
	small := float64(40+rand.IntN(30)) / 100
	other := importConfigWord("seed-")
	shares := map[string]float64{}
	want := func(expression string, share float64) string {
		g.add(expression)
		shares[expression] = share / 100
		return expression
	}
	type ranges struct{ low, over, high, between, both, small, atMost, above, part, rest, cut string }
	mid := (low + high) / 2
	of := func(percent string) ranges {
		return ranges{
			low: want(percent+" <= "+pct(low), low), over: want(percent+" > "+pct(low), 100-low), high: want(percent+" <= "+pct(high), high),
			between: want(percent+" between "+pct(low)+" and "+pct(high), high-low),
			both:    want(percent+" > "+pct(low)+" && "+percent+" <= "+pct(high), high-low),
			small:   want(percent+" <= "+pct(small), small),
			// Of two bounds on the same side the narrower one counts, whichever comes first.
			atMost: want(percent+" <= "+pct(low)+" && "+percent+" <= "+pct(high), low),
			above:  want(percent+" > "+pct(high)+" && "+percent+" > "+pct(low), 100-high),
			part:   want(percent+" between "+pct(low)+" and "+pct(high)+" && "+percent+" <= "+pct(mid), mid-low),
			rest:   want(percent+" > "+pct(mid)+" && "+percent+" between "+pct(low)+" and "+pct(high), high-mid),
			cut:    want(percent+" between "+pct(low)+" and "+pct(100)+" && "+percent+" between 0 and "+pct(high)+" && "+percent+" > "+pct(small), high-low)}
	}
	plain, seeded := of("percent"), of("percent('"+other+"')")
	everyone, nobody := want("percent <= 100", 100), want("percent <= 0", 0)
	want("percent between 0 and 100", 100)
	mixed := want(fmt.Sprintf("percent <= %s && percent('%s') <= %s", pct(high), other, pct(low)), high*low/100)
	impossible := want(fmt.Sprintf("percent <= %s && percent > %s", pct(low), pct(high)), 0)
	// Two seeds have nothing to do with each other either, and more than two parts all count.
	third := importConfigWord("seed-")
	thirdLow := want(fmt.Sprintf("percent('%s') <= %s", third, pct(high)), high)
	seeds := want(fmt.Sprintf("percent('%s') <= %s && percent('%s') <= %s", other, pct(high), third, pct(high)), high*high/100)
	three := want(fmt.Sprintf("percent <= %s && percent('%s') <= %s && percent('%s') <= %s", pct(high), other, pct(high), third, pct(high)), high*high*high/1e4)
	want("percent > 0", 100)
	want("percent('"+other+"') > 0", 100)
	want("percent > 100", 0)
	want(fmt.Sprintf("percent between %s and %s", pct(high), pct(low)), 0)
	want(fmt.Sprintf("percent('%s') between %s and %s", other, pct(low), pct(low)), 0)
	rand.Shuffle(len(g.conditions), func(i, j int) { g.conditions[i], g.conditions[j] = g.conditions[j], g.conditions[i] })

	flagd, lost := importConfigFlags(t, importConfigTemplate{Conditions: g.conditions, Parameters: g.probes()})
	importConfigSilent(t, lost)
	g.read(flagd, users)
	for expression, share := range shares {
		importConfigShare(t, expression, g.in[expression], share)
	}
	for i, u := range users {
		in := func(expression string) bool { return g.in[expression][i] }
		for _, r := range []ranges{plain, seeded} {
			if in(r.over) == in(r.low) || in(r.low) && !in(r.high) || in(r.small) && !in(r.low) ||
				in(r.between) != (in(r.high) && !in(r.low)) || in(r.both) != in(r.between) {
				t.Fatalf("user %s is in %q: %v, %q: %v, %q: %v, %q: %v, %q: %v, %q: %v, which can't be with one random percentage each", u,
					r.small, in(r.small), r.low, in(r.low), r.over, in(r.over), r.high, in(r.high), r.between, in(r.between), r.both, in(r.both))
			}
		}
		for _, r := range []ranges{plain, seeded} {
			if in(r.atMost) != in(r.low) || in(r.above) == in(r.high) || in(r.part) && in(r.rest) ||
				(in(r.part) || in(r.rest)) != in(r.between) || in(r.cut) != in(r.between) {
				t.Fatalf("user %s is in %q: %v, %q: %v, %q: %v, %q: %v, %q: %v, %q: %v, %q: %v, which can't be with one random percentage each", u,
					r.low, in(r.low), r.high, in(r.high), r.atMost, in(r.atMost), r.above, in(r.above), r.part, in(r.part), r.rest, in(r.rest), r.cut, in(r.cut))
			}
		}
		if !in(everyone) || in(nobody) || in(impossible) || in(mixed) != (in(plain.high) && in(seeded.low)) {
			t.Fatalf("user %s is in %q: %v, %q: %v, %q: %v, %q: %v", u, everyone, in(everyone), nobody, in(nobody), impossible, in(impossible), mixed, in(mixed))
		}
		if in(seeds) != (in(seeded.high) && in(thirdLow)) || in(three) != (in(plain.high) && in(seeded.high) && in(thirdLow)) {
			t.Fatalf("user %s is in %q: %v, %q: %v, %q: %v, %q: %v, %q: %v", u, plain.high, in(plain.high), seeded.high, in(seeded.high), thirdLow, in(thirdLow), seeds, in(seeds), three, in(three))
		}
	}
}

// Decimals count, also the third one, in each form and with a seed or none: slices of 0.003 of
// a percent, one in each 0.03, take in a tenth of the users there.
func TestImportConfigSmallPercentages(t *testing.T) {
	const slices = 333
	pct := func(thousandths int) string { return strconv.FormatFloat(float64(thousandths)/1000, 'f', -1, 64) }
	users := importConfigUsers()
	for _, percent := range []string{"percent", "percent('" + importConfigWord("seed-") + "')"} {
		from := 1000 * (5 + rand.IntN(80))
		whole := importConfigCondition{Name: "All of it", Expression: fmt.Sprintf("%s between %s and %s", percent, pct(from), pct(from+30*slices))}
		template := importConfigTemplate{Conditions: []importConfigCondition{whole}, Parameters: map[string]importConfigParameter{
			"whole": {DefaultValue: importConfigValue("out"), ConditionalValues: map[string]map[string]any{whole.Name: importConfigValue("in")}}}}
		add := func(form, value, expression string) {
			p, ok := template.Parameters[form]
			if !ok {
				p = importConfigParameter{DefaultValue: importConfigValue("out"), ConditionalValues: map[string]map[string]any{}}
				template.Parameters[form] = p
			}
			c := importConfigCondition{Name: fmt.Sprintf("%s %d", form, len(p.ConditionalValues)), Expression: percent + " " + expression}
			template.Conditions, p.ConditionalValues[c.Name] = append(template.Conditions, c), importConfigValue(value)
		}
		// The first condition that applies wins, so these say it from below, and those from above.
		for i := range slices {
			at, down := from+30*i, from+30*(slices-1-i)
			add("between", "in", fmt.Sprintf("between %s and %s", pct(at+1), pct(at+4)))
			add("at_most", "out", "<= "+pct(at+1))
			add("at_most", "in", "<= "+pct(at+4))
			add("above", "out", "> "+pct(down+4))
			add("above", "in", "> "+pct(down+1))
		}
		flagd, said := importConfigFlags(t, template)
		importConfigSilent(t, said)
		in := map[string][]bool{}
		for _, u := range users {
			if flagd.value("whole", u) != "in" {
				continue
			}
			for _, form := range []string{"between", "at_most", "above"} {
				in[form] = append(in[form], flagd.value(form, u) == "in")
			}
			if n := len(in["between"]) - 1; in["at_most"][n] != in["between"][n] || in["above"][n] != in["between"][n] {
				t.Fatalf("user %s is in a slice of %s by between: %v, by <=: %v, by >: %v", u, percent, in["between"][n], in["at_most"][n], in["above"][n])
			}
		}
		if len(in["between"]) < 600 {
			t.Fatalf("%d of 12000 users in %q", len(in["between"]), whole.Expression)
		}
		importConfigShare(t, fmt.Sprintf("%d conditions such as %q, of those in %q", slices, template.Conditions[1].Expression, whole.Expression), in["between"], 0.1)
	}
}

// Where several conditions apply, the first one in the template's order wins, and that is
// not the order in which a parameter names them.
func TestImportConfigFirstConditionWins(t *testing.T) {
	users := importConfigUsers()[:4000]
	g := &importConfigGroups{}
	for i := range 6 + rand.IntN(3) {
		percent := []string{"percent", "percent('" + importConfigWord("") + "')"}[i%2]
		from := 5 + rand.IntN(40)
		if i > 3 {
			g.add(fmt.Sprintf("%s > %d && percent('%s') <= %d", percent, from, importConfigWord(""), 40+from))
			continue
		}
		g.add([]string{fmt.Sprintf("%s <= %d", percent, 2*from), fmt.Sprintf("%s > %d", percent, from),
			fmt.Sprintf("%s between %d and %d", percent, from, from+30)}[rand.IntN(3)])
	}
	parameters := g.probes()
	type named struct {
		kind string
		want map[string]any // by condition, "" is the default
	}
	all := map[string]named{}
	for i := range 12 {
		kind := []string{"STRING", "NUMBER", "BOOLEAN", "JSON"}[i%4]
		value := func() (string, any) {
			n := rand.IntN(1e6)
			switch kind {
			case "NUMBER":
				return fmt.Sprint(n), float64(n)
			case "BOOLEAN":
				return fmt.Sprint(n%2 == 0), n%2 == 0
			case "JSON":
				return fmt.Sprintf(`{"n": %d}`, n), map[string]any{"n": float64(n)}
			}
			return fmt.Sprint("v", n), fmt.Sprint("v", n)
		}
		text, v := value()
		p := importConfigParameter{ValueType: kind, DefaultValue: importConfigValue(text), ConditionalValues: map[string]map[string]any{}}
		n := named{kind: kind, want: map[string]any{"": v}}
		if i%5 == 4 {
			p.DefaultValue, n.want[""] = map[string]any{"useInAppDefault": true}, importConfigNone
		}
		for _, at := range rand.Perm(len(g.conditions))[:2+rand.IntN(len(g.conditions)-2)] {
			c := g.conditions[at].Name
			text, v := value()
			p.ConditionalValues[c], n.want[c] = importConfigValue(text), v
		}
		name := importConfigWord("p")
		parameters[name], all[name] = p, n
	}
	template := importConfigTemplate{Conditions: g.conditions, Parameters: map[string]importConfigParameter{}}
	template.ParameterGroups = map[string]importConfigGroup{"Some": {Parameters: map[string]importConfigParameter{}}}
	for name, p := range parameters {
		if rand.IntN(2) == 0 {
			template.Parameters[name] = p
		} else {
			template.ParameterGroups["Some"].Parameters[name] = p
		}
	}
	flagd, said := importConfigFlags(t, template)
	importConfigSilent(t, said)
	g.read(flagd, users)
	for name, p := range all {
		for i, u := range users {
			want, by := p.want[""], "the default"
			for _, c := range g.conditions {
				if v, ok := p.want[c.Name]; ok && g.in[c.Expression][i] {
					want, by = v, c.Name
					break
				}
			}
			if got := flagd.value(name, u); !reflect.DeepEqual(got, want) {
				t.Fatalf("user %s gets %v for %s (%s), want %v by %s\n%s", u, got, name, p.kind, want, by, template)
			}
		}
	}
}

// What has no counterpart is named, with whatever goes without it, and nothing else changes.
func TestImportConfigSaysWhatIsLost(t *testing.T) {
	users := importConfigUsers()[:1500]
	g := &importConfigGroups{}
	seed := importConfigWord("")
	first, second := g.add("percent <= 40"), g.add("percent('"+seed+"') <= 50")
	var lost []importConfigCondition
	for _, expression := range []string{
		"device.os == 'ios'", "device.country in ['US', 'DE']", "app.version.>=(['2.1.0'])", "dateTime < dateTime('2027-01-01T00:00:00')",
		"app.userProperty['plan'].exactlyMatches(['percent <= 10'])", "app.customSignal['percent'] <= 10",
		"percent <= 20 && device.os == 'android'", "device.language in ['de'] && percent('" + seed + "') <= 30",
		"percent('" + seed + "') between 10 and 20 && app.audiences.inAtLeastOne(['x'])",
		"percent <= 60 && percent('" + seed + "') <= 70 && device.os == 'ios'",
		"percent <= 10 || percent('" + seed + "') <= 10", "percent <= 10 || percent > 90", "!(percent <= 10)",
		"percent < 10", "percent('" + seed + "') >= 90", "percent == 10", "percent != 10",
	} {
		lost = append(lost, importConfigCondition{Name: importConfigWord("Lost ") + " " + importConfigWord(""), Expression: expression})
	}
	parameters := g.probes()
	uses, all := map[string][]string{}, []string{}
	type kept struct{ first, second bool }
	keeps := map[string]kept{}
	for i := range 2 * len(lost) {
		name := importConfigWord("p")
		p := importConfigParameter{DefaultValue: importConfigValue("default"), ConditionalValues: map[string]map[string]any{}}
		k := kept{i%2 == 0, i%3 == 0}
		if k.first {
			p.ConditionalValues[first.Name] = importConfigValue("first")
		}
		if k.second {
			p.ConditionalValues[second.Name] = importConfigValue("second")
		}
		for j, c := range lost {
			if j == i%len(lost) || rand.IntN(4) == 0 {
				p.ConditionalValues[c.Name] = importConfigValue(importConfigWord("lost "))
				uses[c.Name] = append(uses[c.Name], name)
			}
		}
		parameters[name], keeps[name] = p, k
		all = append(all, name)
	}
	whole := importConfigWord("p")
	parameters[whole] = importConfigParameter{DefaultValue: importConfigValue("default")}
	all, keeps[whole] = append(all, whole), kept{}

	// Values that Firebase works out itself, or leaves to the app, have none either. Another
	// parameter with a plain value under the same condition loses nothing.
	shared := map[string]string{} // parameters with a plain value, by condition
	var shares []importConfigCondition
	for _, v := range []map[string]any{
		{"personalizationValue": map[string]any{"personalizationId": importConfigWord("id")}},
		{"rolloutValue": map[string]any{"rolloutId": "rollout_1", "value": "rolled", "percent": 10}},
		{"useInAppDefault": true},
	} {
		c := g.add(fmt.Sprintf("percent('%s') <= %d", importConfigWord(""), 30+rand.IntN(40)))
		name, plain := importConfigWord("p"), importConfigWord("p")
		parameters[name] = importConfigParameter{DefaultValue: importConfigValue("default"), ConditionalValues: map[string]map[string]any{c.Name: v, first.Name: importConfigValue("first")}}
		parameters[plain] = importConfigParameter{DefaultValue: importConfigValue("default"), ConditionalValues: map[string]map[string]any{c.Name: importConfigValue("shared")}}
		shares, shared[c.Name] = append(shares, c), plain
		lost, uses[c.Name], keeps[name], all = append(lost, c), []string{name}, kept{first: true}, append(all, name, plain)
	}

	for name, p := range g.probes() {
		parameters[name] = p
	}

	// Where the parameter's default is the app's as well, the app's under a condition is just that.
	inApp := importConfigWord("p")
	parameters[inApp] = importConfigParameter{DefaultValue: map[string]any{"useInAppDefault": true}, ConditionalValues: map[string]map[string]any{
		first.Name: {"useInAppDefault": true}, second.Name: importConfigValue("second")}}
	all = append(all, inApp)

	// Under a condition without a counterpart that is lost, as it stands before another value.
	before := importConfigWord("p")
	parameters[before] = importConfigParameter{DefaultValue: map[string]any{"useInAppDefault": true}, ConditionalValues: map[string]map[string]any{
		lost[0].Name: {"useInAppDefault": true}, second.Name: importConfigValue("second")}}
	uses[lost[0].Name], all = append(uses[lost[0].Name], before), append(all, before)

	// The ones that are lost come first, last and between.
	conditions := slices.Clone(lost)
	rand.Shuffle(len(conditions), func(i, j int) { conditions[i], conditions[j] = conditions[j], conditions[i] })
	at := 1 + rand.IntN(len(conditions)-1)
	conditions = slices.Concat(conditions[:at], []importConfigCondition{first}, conditions[at:at+1], []importConfigCondition{second}, conditions[at+1:])
	unused := importConfigCondition{Name: importConfigWord("Unused "), Expression: "device.os == 'ios'"}
	conditions = append(conditions, unused)

	// Parameters in groups lose what they lose like any other.
	template := importConfigTemplate{Conditions: conditions, Parameters: map[string]importConfigParameter{}, ParameterGroups: map[string]importConfigGroup{}}
	for name, p := range parameters {
		group := []string{"", "One", "Another"}[rand.IntN(3)]
		if group == "" {
			template.Parameters[name] = p
			continue
		}
		if template.ParameterGroups[group].Parameters == nil {
			template.ParameterGroups[group] = importConfigGroup{Parameters: map[string]importConfigParameter{}}
		}
		template.ParameterGroups[group].Parameters[name] = p
	}
	flagd, said := importConfigFlags(t, template)
	for _, c := range lost {
		var line string
		for l := range strings.Lines(said) {
			if strings.Contains(l, c.Name) {
				if line != "" {
					t.Errorf("condition %q has more than one line:\n%s", c.Name, said)
				}
				line += l
			}
		}
		for _, name := range all {
			if got, want := strings.Contains(line, name), slices.Contains(uses[c.Name], name); got != want {
				t.Errorf("condition %q (%s) is lost to %q, and what the command says of it is\n%s\nnames %s: %v", c.Name, c.Expression, uses[c.Name], line, name, got)
			}
		}
	}
	if n := strings.Count(said, "\n"); n != len(lost) {
		t.Errorf("%d lines for %d lost conditions:\n%s", n, len(lost), said)
	}
	for _, name := range []string{first.Name, second.Name, whole, inApp, unused.Name} {
		if strings.Contains(said, name) {
			t.Errorf("%q came over whole or is of no use to anybody, and still the command says of it:\n%s", name, said)
		}
	}
	for _, c := range lost {
		if strings.Contains(flagd.printed, "lost ") {
			t.Fatalf("the value of a lost condition such as %q is in the flag set:\n%s", c.Name, flagd.printed)
		}
	}
	g.read(flagd, users)
	for i, u := range users {
		for _, c := range shares {
			want := "default"
			if g.in[c.Expression][i] {
				want = "shared"
			}
			if got := flagd.value(shared[c.Name], u); got != want {
				t.Fatalf("user %s gets %v for %s, want %s\n%s", u, got, shared[c.Name], want, template)
			}
		}
		want := importConfigNone
		if !g.in[first.Expression][i] && g.in[second.Expression][i] {
			want = "second"
		}
		if got := flagd.value(inApp, u); got != want {
			t.Fatalf("user %s gets %v for %s, want %s\n%s", u, got, inApp, want, template)
		}
		if want = importConfigNone; g.in[second.Expression][i] {
			want = "second"
		}
		if got := flagd.value(before, u); got != want {
			t.Fatalf("user %s gets %v for %s, want %s\n%s", u, got, before, want, template)
		}
	}
	for name, k := range keeps {
		for i, u := range users {
			want := "default"
			if k.first && g.in[first.Expression][i] {
				want = "first"
			} else if k.second && g.in[second.Expression][i] {
				want = "second"
			}
			if got := flagd.value(name, u); got != want {
				t.Fatalf("user %s gets %v for %s, want %s\n%s", u, got, name, want, template)
			}
		}
	}
}

// What isn't a template is an error, and nothing goes to publish.
func TestImportConfigRefuses(t *testing.T) {
	name := importConfigWord("p")
	one := func(kind, value string) string {
		return importConfigTemplate{Parameters: map[string]importConfigParameter{name: {DefaultValue: importConfigValue(value), ValueType: kind}}}.String()
	}
	grouped := func(kind, value string) string {
		return importConfigTemplate{Parameters: map[string]importConfigParameter{"fine": {DefaultValue: importConfigValue("fine")}},
			ParameterGroups: map[string]importConfigGroup{"Some": {Parameters: map[string]importConfigParameter{name: {DefaultValue: importConfigValue(value), ValueType: kind}}}}}.String()
	}
	below := func(expression, group, kind, value, other string) string {
		parameters := map[string]importConfigParameter{name: {DefaultValue: importConfigValue(value), ValueType: kind,
			ConditionalValues: map[string]map[string]any{"Some": importConfigValue(other)}}}
		template := importConfigTemplate{Conditions: []importConfigCondition{{Name: "Some", Expression: expression}}, Parameters: parameters}
		if group != "" {
			template.Parameters, template.ParameterGroups = nil, map[string]importConfigGroup{group: {Parameters: parameters}}
		}
		return template.String()
	}
	under := func(kind, value, other string) string { return below("percent <= 10", "", kind, value, other) }
	lost := "device.os == 'ios'"
	for _, template := range []string{grouped("NUMBER", "7"), under("BOOLEAN", "true", "false"), below("percent <= 10", "G", "NUMBER", "7", "-8.5e3"),
		below(lost, "", "NUMBER", "7", "8"), below(lost, "G", "JSON", "{}", `{"a": null}`)} {
		if r := importConfig(t, template); r.exit != 0 {
			t.Fatalf("a template with nothing wrong: exits with %d: %s\n%s", r.exit, r.stderr, template)
		}
	}
	if r := importConfig(t, one("NUMBER", "7")); r.exit != 0 {
		t.Fatalf("a template with one number: exits with %d: %s", r.exit, r.stderr)
	}
	for _, c := range []struct{ what, template, names string }{
		{"no JSON", `{"parameters": {`, ""},
		{"a list", `[]`, ""},
		{"no parameters", `{"conditions": [], "parameters": {}}`, ""},
		{"a number that is none", one("NUMBER", "seven"), name},
		{"neither yes nor no", one("BOOLEAN", "perhaps"), name},
		{"broken JSON", one("JSON", `{"a": `), name},
		{"two of JSON", one("JSON", `{"a": 1} {"b": 2}`), name},
		{"a digit that is no boolean", one("BOOLEAN", "1"), name},
		{"a letter that is no boolean", one("BOOLEAN", "f"), name},
		{"no value where one has to be a number", one("NUMBER", ""), name},
		{"what no JSON can hold as a number", one("NUMBER", "NaN"), name},
		{"a number without an end", one("NUMBER", "Infinity"), name},
		{"no groups with parameters", `{"parameterGroups": {"Some": {"parameters": {}}}}`, ""},
		{"a number that is none, in a group", grouped("NUMBER", "seven"), name},
		{"neither yes nor no, in a group", grouped("BOOLEAN", "0"), name},
		{"a number that is none, under a condition", under("NUMBER", "7", "seven"), name},
		{"neither yes nor no, under a condition", under("BOOLEAN", "true", "1"), name},
		{"broken JSON, under a condition", under("JSON", "{}", "{"), name},
		{"a number that is none, under a condition in a group", below("percent <= 10", "G", "NUMBER", "7", "seven"), name},
		{"neither yes nor no, under a condition in a group", below("percent <= 10", "G", "BOOLEAN", "true", "yes"), name},
		{"a number that is none, under a condition without a counterpart", below(lost, "", "NUMBER", "7", "seven"), name},
		{"neither yes nor no, under one in a group", below(lost, "G", "BOOLEAN", "true", "0"), name},
		{"broken JSON, under a condition without a counterpart", below(lost, "", "JSON", "{}", "{"), name},
		{"capital letters", one("BOOLEAN", "TRUE"), name},
		{"a capital letter", one("BOOLEAN", "False"), name},
		{"a capital letter, under a condition", under("BOOLEAN", "true", "True"), name},
		{"no value where one has to be true or false", one("BOOLEAN", ""), name},
		{"a number without an end, below 0", one("NUMBER", "-Infinity"), name},
		{"a number without an end, in short", one("NUMBER", "Inf"), name},
		{"a number without an end, under a condition", under("NUMBER", "7", "inf"), name},
		{"a number in a way that JSON hasn't", one("NUMBER", "0x10"), name},
		{"a number with a line in it", one("NUMBER", "1_000"), name},
		{"a number as a text", one("NUMBER", `"7"`), name},
		{"null as a number", one("NUMBER", "null"), name},
		{"nothing as JSON", one("JSON", ""), name},
		{"null as JSON", one("JSON", "null"), name},
		{"null as JSON, under a condition", under("JSON", "{}", "null"), name},
		{"JSON of another type under a condition", under("JSON", "{}", "7"), name},
	} {
		if r := importConfig(t, c.template); r.exit == 0 || r.stdout != "" || r.stderr == "" || !strings.Contains(r.stderr, c.names) {
			t.Errorf("%s: exits with %d and prints %q, want an error with %q in it, and nothing on the standard output: %s", c.what, r.exit, r.stdout, c.names, r.stderr)
		}
	}
}

// What a person sees: a template goes in, a flag set comes out, and a line on what didn't.
func TestImportConfigDemo(t *testing.T) {
	template := importConfigTemplate{
		Conditions: []importConfigCondition{{Name: "iPhones", Expression: "device.os == 'ios'"}, {Name: "A quarter", Expression: "percent <= 25"}},
		Parameters: map[string]importConfigParameter{"new_checkout": {ValueType: "BOOLEAN", DefaultValue: importConfigValue("false"),
			ConditionalValues: map[string]map[string]any{"iPhones": importConfigValue("true"), "A quarter": importConfigValue("true")}}},
	}
	r := importConfig(t, template.String())
	said := r.stderr
	if lines := strings.Split(said, "\n"); len(lines) > 4 {
		said = "...\n" + strings.Join(lines[len(lines)-2:], "\n") // without the usage, before there is such a command
	}
	var flags bytes.Buffer
	_ = json.Compact(&flags, []byte(r.stdout))
	fmt.Printf("In template.json, new_checkout is false, but true for iPhones, and for A quarter of all users.\n"+
		"$ flyerbase config import template.json > flags.json\n%s$ cat flags.json\n%s\n", said, flags.String())
	if r.exit != 0 {
		t.Fatalf("exits with %d", r.exit)
	}
	set, err := config.Parse([]byte(r.stdout))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.stderr, "iPhones") || !strings.Contains(r.stderr, "new_checkout") || strings.Contains(r.stderr, "A quarter") {
		t.Errorf("want a word on iPhones and new_checkout, and none on A quarter: %s", r.stderr)
	}
	flagd := newImportConfigFlagd(t, set, r.stdout)
	users := importConfigUsers()
	on := make([]bool, len(users))
	n := 0
	for i, u := range users {
		if on[i] = flagd.value("new_checkout", u) == true; on[i] {
			n++
		}
	}
	fmt.Printf("With flags.json, new_checkout is true for about %.0f of 20 users.\n", 20*float64(n)/float64(len(users)))
	importConfigShare(t, "new_checkout", on, 0.25)
}
