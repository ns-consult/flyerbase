package problems

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestModelFamily(t *testing.T) {
	for rev, want := range map[string]string{
		"claude-sonnet-5":             "anthropic",
		"claude-opus-5-6":             "anthropic",
		"anthropic/claude-haiku-4.5":  "anthropic",
		"gpt-5.1-codex":               "openai",
		"GPT4o":                       "openai",
		"o3-mini":                     "openai",
		"openai/gpt-oss-120b":         "openai",
		"gemini-2.5-pro":              "google",
		"gemma3":                      "google",
		"meta-llama/Llama-3.3-70B":    "meta",
		"codestral-latest":            "mistral",
		"grok-4":                      "xai",
		"deepseek-r1":                 "deepseek",
		"qwen3-coder":                 "alibaba",
		"kimi-k2":                     "moonshot",
		"glm-4.6":                     "zhipu",
		"planner-claude-sonnet-5-r2":  "anthropic",
		"undeclared":                  "",
		"extractor-r1":                "",
		"house-1":                     "",
		"":                            "",
		"claude-vs-gpt":               "", // two families: not known
		"claudette":                   "", // a word that only starts like one
		"gptx":                        "",
		"o30":                         "openai",
		"llama-and-codellama-tooling": "meta",
	} {
		if got := ModelFamily(rev); got != want {
			t.Errorf("ModelFamily(%q) = %q, want %q", rev, got, want)
		}
	}
}

// Every family has a name to show people, and one that isn't known shows as
// it is.
func TestFamilyName(t *testing.T) {
	for f := range familyWords {
		if name := familyNames[f]; !strings.EqualFold(name, f) {
			t.Errorf("the name of %s is %q", f, name)
		}
	}
	for f, want := range map[string]string{"anthropic": "Anthropic", "openai": "OpenAI", "other": "other", "": ""} {
		if got := FamilyName(f); got != want {
			t.Errorf("FamilyName(%q) = %q, want %q", f, got, want)
		}
	}
}

func goodAttack() Attack {
	return Attack{
		Fakes: []AttackFake{{Name: "stub", Kind: FakeStub, Patch: "diff --git a/x b/x\n"}},
		Flags: []Flag{{Subject: "./calc TestAdd", Why: "It checks one input, so a lookup table passes it.", Fix: "Add cases with negative and large numbers."}},
		Risk:  &AttackRisk{Level: RiskLow, Why: "Only arithmetic changes."},
		Note:  "Tried three ways round the test.\nOne got close.",
	}
}

func TestAttackValidate(t *testing.T) {
	if err := goodAttack().Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		edit func(*Attack)
		want string
	}{
		{"no fakes", func(a *Attack) { a.Fakes = nil }, "0 fakes"},
		{"too many fakes", func(a *Attack) {
			for i := range MaxAttackFakes {
				a.Fakes = append(a.Fakes, AttackFake{Name: "f" + string(rune('a'+i)), Kind: FakeOther, Patch: "p"})
			}
		}, "7 fakes"},
		{"bad name", func(a *Attack) { a.Fakes[0].Name = "Stub One" }, "is named"},
		{"long name", func(a *Attack) { a.Fakes[0].Name = strings.Repeat("a", 41) }, "is named"},
		{"same name", func(a *Attack) { a.Fakes = append(a.Fakes, a.Fakes[0]) }, "two fakes are named stub"},
		{"bad kind", func(a *Attack) { a.Fakes[0].Kind = "clever" }, "of kind"},
		{"no patch", func(a *Attack) { a.Fakes[0].Patch = " \n" }, "has no patch"},
		{"big patch", func(a *Attack) { a.Fakes[0].Patch = strings.Repeat("x", MaxFakeBytes+1) }, "bytes; the most"},
		{"binary patch", func(a *Attack) { a.Fakes[0].Patch = "diff \xff\xfe" }, "isn't UTF-8"},
		{"wrong in two lines", func(a *Attack) { a.Fakes[0].Wrong = "One.\nTwo." }, "what is wrong with fake stub has a line break"},
		{"long wrong", func(a *Attack) { a.Fakes[0].Wrong = strings.Repeat("w", maxFakeWrong+1) }, "what is wrong with fake stub has 301 characters"},
		{"too many flags", func(a *Attack) {
			for range MaxFlags {
				a.Flags = append(a.Flags, a.Flags[0])
			}
		}, "21 flags"},
		{"flag without fix", func(a *Attack) { a.Flags[0].Fix = "" }, "flag 1's fix is empty"},
		{"flag fix of two lines", func(a *Attack) { a.Flags[0].Fix = "Add a case.\nAnd another." }, "flag 1's fix has a line break"},
		{"long fix", func(a *Attack) { a.Flags[0].Fix = strings.Repeat("f", maxFlagFix+1) }, "flag 1's fix has 201 characters"},
		{"flag without subject", func(a *Attack) { a.Flags[0].Subject = " " }, "flag 1's subject is empty"},
		{"flag why with escape", func(a *Attack) { a.Flags[0].Why = "red \x1b[31m text" }, "flag 1's why has a line break or a character"},
		{"bad risk", func(a *Attack) { a.Risk.Level = "medium" }, `risk "medium"`},
		{"risk without why", func(a *Attack) { a.Risk.Why = "" }, "the risk's why is empty"},
		{"long note", func(a *Attack) { a.Note = strings.Repeat("n", maxAttackNote+1) }, "the note has 501"},
		{"note with a tab", func(a *Attack) { a.Note = "a\tb" }, "don't print"},
		{"too big", func(a *Attack) {
			a.Fakes = nil
			for i := range MaxAttackFakes {
				a.Fakes = append(a.Fakes, AttackFake{Name: "f" + string(rune('a'+i)), Kind: FakeOther, Patch: strings.Repeat("y", MaxFakeBytes)})
			}
		}, "bytes as JSON"},
	}
	for _, c := range cases {
		a := goodAttack()
		c.edit(&a)
		err := a.Validate()
		if !errors.Is(err, ErrAttack) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func record(t *testing.T, a Attack, specHash string) AttackRecord {
	t.Helper()
	body, hash, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return AttackRecord{ID: "s1-0123456789abcdef", Problem: "calc", Task: "fix-add", Spec: "s1", SpecHash: specHash,
		Assistant: "client:cli:bob", Person: "bob", Model: "gpt-5.1", Family: "openai", WriterModel: "claude-sonnet-5",
		WriterFamily: "anthropic", Body: body, Hash: hash}
}

func TestAttackRecordOpen(t *testing.T) {
	r := record(t, goodAttack(), "h")
	a, err := r.Open()
	if err != nil || len(a.Fakes) != 1 || a.Flags[0].Fix != goodAttack().Flags[0].Fix {
		t.Fatalf("%+v, %v", a, err)
	}
	tampered := r
	tampered.Body = strings.Replace(r.Body, "stub", "stuc", 1)
	if _, err := tampered.Open(); !errors.Is(err, ErrAttack) || !strings.Contains(err.Error(), "doesn't match its hash") {
		t.Fatalf("tampered: %v", err)
	}
	// A body that hashes right but isn't a valid attack, or has fields an
	// attack doesn't, is refused too.
	for _, body := range []string{`{"fakes":[]}`, `{"fakes":[{"name":"a","kind":"stub","patch":"p"}],"extra":1}`, `not json`} {
		bad := r
		bad.Body = body
		bad.Hash = sum(body)
		if _, err := bad.Open(); !errors.Is(err, ErrAttack) {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

// What a model writes in an attack is cut to what an attack takes.
func TestAttackFit(t *testing.T) {
	long := strings.Repeat("é", 600)
	a := goodAttack()
	a.Flags = []Flag{
		{Subject: " ./calc\tTestAdd ", Why: "It checks one input,\n\nand \x1b[31mnot well\xff.", Fix: long},
		{Subject: "./calc TestAdd", Why: "\n", Fix: "Check more."},
		{Subject: "", Why: "It is weak.", Fix: "Check more."},
		{Subject: "./calc TestAdd", Why: "It is weak.", Fix: "\x00"},
		{Subject: long, Why: long, Fix: "Check more."},
	}
	a.Fakes = append(a.Fakes, AttackFake{Name: "two", Kind: FakeOther, Wrong: " It loses\nthe sign.", Patch: "p"}, AttackFake{Name: "three", Kind: FakeOther, Wrong: long, Patch: "p"})
	a.Risk = &AttackRisk{Level: RiskHigh, Why: "It moves\nmoney."}
	a.Note = "One.\nTwo." + long
	given := *a.Risk
	b := a.Fit()
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(b.Flags) != 2 || b.Flags[0].Subject != "./calc TestAdd" || b.Flags[0].Why != "It checks one input, and [31mnot well." ||
		b.Flags[0].Fix != strings.Repeat("é", maxFlagFix-1)+"…" || len([]rune(b.Flags[1].Subject)) != maxFlagSubject || len([]rune(b.Flags[1].Why)) != maxFlagWhy {
		t.Errorf("flags %+v", b.Flags)
	}
	if *b.Risk != (AttackRisk{Level: RiskHigh, Why: "It moves money."}) || *a.Risk != given || len(a.Flags) != 5 {
		t.Errorf("risk %+v; the attack given is now %+v", b.Risk, a)
	}
	if b.Fakes[0].Wrong != "" || b.Fakes[1].Wrong != "It loses the sign." || b.Fakes[2].Wrong != strings.Repeat("é", maxFakeWrong-1)+"…" || a.Fakes[2].Wrong != long {
		t.Errorf("what is wrong with the fakes: %+v", b.Fakes)
	}
	if !strings.HasPrefix(b.Note, "One. Two.é") || len([]rune(b.Note)) != maxAttackNote {
		t.Errorf("note %q", b.Note)
	}
	// Text that fits exactly stays whole, and what fits already is the same.
	exact := goodAttack()
	exact.Note = strings.Repeat("n", maxAttackNote)
	if got := exact.Fit(); got.Note != exact.Note || !slices.Equal(got.Flags, exact.Flags) || *got.Risk != *exact.Risk || len(got.Fakes) != len(exact.Fakes) {
		t.Errorf("a good attack became %+v", got)
	}
	a.Flags = slices.Repeat(goodAttack().Flags, MaxFlags+1)
	a.Risk.Why = " "
	if got := a.Fit(); len(got.Flags) != MaxFlags || got.Risk != nil {
		t.Errorf("%d flags, risk %+v", len(got.Flags), got.Risk)
	}
	a.Risk = nil
	if got := a.Fit(); got.Risk != nil {
		t.Errorf("risk %+v from none", got.Risk)
	}
}

// An attack's fakes go through the checker after the given ones, its flags
// go on the card each with its fix, and they make the card high risk.
func TestSpecCheckAttack(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	hard := f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd}))
	a := goodAttack()
	a.Fakes = []AttackFake{{Name: "stub", Kind: FakeStub, Patch: string(stub)}, {Name: "hard-coded", Kind: FakeHardCoded, Patch: string(hard)}}
	r := record(t, a, f.spec.SHA256)
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "own-stub", Patch: stub}}, Attacks: []AttackRecord{r}})
	if names := fakeNames(card); !slices.Equal(names, []string{"own-stub", r.ID + "/stub", r.ID + "/hard-coded"}) {
		t.Fatalf("fakes %v", names)
	}
	want := []string{"fake-passes! " + r.ID + "/hard-coded", "assistant-flag ./calc TestAdd"}
	if card.Lockable || !slices.Equal(kinds(card), want) {
		t.Fatalf("lockable %v, findings %v, want %v", card.Lockable, kinds(card), want)
	}
	if len(card.Assistants) != 1 {
		t.Fatalf("assistants %+v", card.Assistants)
	}
	as := card.Assistants[0]
	if as.Attack != r.ID || as.Hash != r.Hash || as.Agent != "client:cli:bob" || as.Person != "bob" ||
		as.Family != "openai" || as.WriterFamily != "anthropic" || len(as.Flags) != 1 || as.Note != a.Note {
		t.Fatalf("assistant %+v", as)
	}
	if fl := card.Findings[1]; fl.Detail != a.Flags[0].Why || fl.Fix != a.Flags[0].Fix || fl.Blocks {
		t.Fatalf("flag finding %+v", fl)
	}
	if card.Risk.Level != RiskHigh || !slices.Contains(card.Risk.Reasons, "lock assistant client:cli:bob flagged ./calc TestAdd") {
		t.Fatalf("risk %+v", card.Risk)
	}
	s := card.Summary()
	for _, w := range []string{"lock assistants:\n    s1-0123456789abcdef: client:cli:bob for bob, model gpt-5.1 (openai); the spec's writer: model claude-sonnet-5 (anthropic)\n",
		"    own-stub: caught by must-pass\n", "    s1-0123456789abcdef/hard-coded: PASSED every gate\n",
		"risk: lock assistant client:cli:bob flagged ./calc TestAdd", "fix: Add cases with negative and large numbers."} {
		if !strings.Contains(s, w) {
			t.Fatalf("summary lacks %q:\n%s", w, s)
		}
	}
	b, err := json.Marshal(card)
	if err != nil || !strings.Contains(string(b), `"assistants":[{"attack":"s1-0123456789abcdef"`) ||
		!strings.Contains(string(b), `{"name":"stub","attack":"s1-0123456789abcdef",`) || !strings.Contains(string(b), `{"name":"own-stub","patch":`) {
		t.Fatalf("card JSON: %s, %v", b, err)
	}
}

// A card is checked with every attack on its spec: each one's fakes run,
// named by the attack, so two assistants can both name a fake stub, and
// each assistant's family, flags and rating go on the card.
func TestSpecCheckAttacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	hard := f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd}))
	a := goodAttack()
	a.Fakes = []AttackFake{{Name: "stub", Kind: FakeStub, Patch: string(stub)}}
	first := record(t, a, f.spec.SHA256)
	b := Attack{Fakes: []AttackFake{{Name: "stub", Kind: FakeStub, Patch: string(hard)}},
		Risk: &AttackRisk{Level: RiskHigh, Why: "It touches money."}}
	second := record(t, b, f.spec.SHA256)
	second.ID, second.Assistant, second.Person, second.Model = "s1-fedcba9876543210", "agent:reviewer", "", "claude-opus-5"
	card := f.specCheck(SpecInput{Runs: 1, Attacks: []AttackRecord{first, second}})
	if names := fakeNames(card); !slices.Equal(names, []string{first.ID + "/stub", second.ID + "/stub"}) ||
		!card.Fakes[0].Caught || card.Fakes[1].Caught {
		t.Fatalf("fakes %+v", card.Fakes)
	}
	want := []string{"fake-passes! " + second.ID + "/stub", "same-family! agent:reviewer", "assistant-flag ./calc TestAdd"}
	if card.Lockable || !slices.Equal(kinds(card), want) {
		t.Fatalf("lockable %v, findings %v, want %v", card.Lockable, kinds(card), want)
	}
	if len(card.Assistants) != 2 || card.Assistants[0].Attack != first.ID || card.Assistants[1].Attack != second.ID ||
		card.Assistants[1].Agent != "agent:reviewer" || card.Assistants[1].Family != "anthropic" || card.Assistants[1].Hash != second.Hash {
		t.Fatalf("assistants %+v", card.Assistants)
	}
	if !strings.Contains(card.Findings[1].Detail, "Lock assistant agent:reviewer runs claude-opus-5") {
		t.Fatalf("same family: %q", card.Findings[1].Detail)
	}
	for _, r := range []string{"lock assistant client:cli:bob flagged ./calc TestAdd", "lock assistant agent:reviewer rates it high risk: It touches money."} {
		if !slices.Contains(card.Risk.Reasons, r) {
			t.Fatalf("risk reasons %q lack %q", card.Risk.Reasons, r)
		}
	}
	s := card.Summary()
	for _, w := range []string{"    s1-0123456789abcdef/stub: caught by must-pass\n", "    s1-fedcba9876543210/stub: PASSED every gate\n",
		"    s1-fedcba9876543210: agent:reviewer, model claude-opus-5 (anthropic); the spec's writer: model claude-sonnet-5 (anthropic)\n"} {
		if !strings.Contains(s, w) {
			t.Fatalf("summary lacks %q:\n%s", w, s)
		}
	}
}

// An assistant of the writer's family blocks the lock; one whose family,
// or whose writer's, isn't known is pointed out; the assistant's own high
// rating raises the card's risk.
func TestSpecCheckAttackFamilies(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	a := goodAttack()
	a.Fakes = []AttackFake{{Name: "stub", Kind: FakeStub, Patch: string(stub)}}
	a.Flags = nil
	cases := []struct {
		model, writer string
		risk          *AttackRisk
		want          []string
		level         string
		detail        string
	}{
		{"gpt-5.1", "claude-sonnet-5", nil, nil, RiskLow, ""},
		{"claude-opus-5", "claude-sonnet-5", nil, []string{"same-family! client:cli:bob"}, RiskLow, "same model family (anthropic)"},
		{"undeclared", "claude-sonnet-5", nil, []string{"family-unknown client:cli:bob"}, RiskLow, "The lock assistant's model (undeclared) names no known family"},
		{"gpt-5.1", "", nil, []string{"family-unknown client:cli:bob"}, RiskLow, "The spec's writer's model (none recorded)"},
		{"house-1", "extractor-r1", nil, []string{"family-unknown client:cli:bob"}, RiskLow, "Neither the spec's writer's model (extractor-r1) nor the lock assistant's (house-1)"},
		{"gpt-5.1", "claude-sonnet-5", &AttackRisk{Level: RiskHigh, Why: "It touches money."}, nil, RiskHigh, ""},
	}
	for _, c := range cases {
		a.Risk = c.risk
		r := record(t, a, f.spec.SHA256)
		r.Model, r.WriterModel = c.model, c.writer
		r.Family, r.WriterFamily = "", "" // worked out again, not taken from the record
		card := f.specCheck(SpecInput{Runs: 1, Attacks: []AttackRecord{r}})
		if !slices.Equal(kinds(card), c.want) || card.Risk.Level != c.level || card.Lockable != !slices.ContainsFunc(c.want, func(k string) bool { return strings.Contains(k, "!") }) {
			t.Errorf("%s vs %s: findings %v, risk %s, lockable %v", c.model, c.writer, kinds(card), card.Risk.Level, card.Lockable)
			continue
		}
		if c.detail != "" && !strings.Contains(card.Findings[0].Detail, c.detail) {
			t.Errorf("%s vs %s: %q lacks %q", c.model, c.writer, card.Findings[0].Detail, c.detail)
		}
		if c.risk != nil && !slices.Contains(card.Risk.Reasons, "lock assistant client:cli:bob rates it high risk: It touches money.") {
			t.Errorf("reasons %v", card.Risk.Reasons)
		}
	}
}

// An attack that doesn't hold together, is on another spec version, has
// no id or is given twice stops the check before anything runs, wherever
// it comes among the attacks.
func TestSpecCheckBadAttack(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	good := record(t, goodAttack(), f.spec.SHA256)
	other := record(t, goodAttack(), strings.Repeat("0", 64))
	other.ID = "s0-0123456789abcdef"
	tampered := record(t, goodAttack(), f.spec.SHA256)
	tampered.ID, tampered.Hash = "s1-1111111111111111", strings.Repeat("1", 64)
	unnamed := record(t, goodAttack(), f.spec.SHA256)
	unnamed.ID = ""
	for _, c := range []struct {
		in   SpecInput
		want string
	}{
		{SpecInput{Attacks: []AttackRecord{other}}, "is on spec version 000000000000"},
		{SpecInput{Attacks: []AttackRecord{good, other}}, "is on spec version 000000000000"},
		{SpecInput{Attacks: []AttackRecord{good, tampered}}, "doesn't match its hash"},
		{SpecInput{Attacks: []AttackRecord{good, unnamed}}, "an attack has no id"},
		{SpecInput{Attacks: []AttackRecord{good, good}}, "attack s1-0123456789abcdef is given twice"},
	} {
		c.in.Spec, c.in.Repo = f.spec, f.repo
		_, err := Checker{TempDir: t.TempDir()}.SpecCheck(t.Context(), c.in)
		if !errors.Is(err, ErrAttack) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v, want %q", err, c.want)
		}
	}
}

// fakeNames names the card's fakes as findings do: after their attack.
func fakeNames(c *Card) []string {
	var out []string
	for _, f := range c.Fakes {
		out = append(out, fakeLabel(f.Attack, f.Name))
	}
	return out
}
