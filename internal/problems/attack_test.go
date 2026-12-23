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
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "own-stub", Patch: stub}}, Attack: &r})
	if names := fakeNames(card); !slices.Equal(names, []string{"own-stub", "stub", "hard-coded"}) {
		t.Fatalf("fakes %v", names)
	}
	want := []string{"fake-passes! hard-coded", "assistant-flag ./calc TestAdd"}
	if card.Lockable || !slices.Equal(kinds(card), want) {
		t.Fatalf("lockable %v, findings %v, want %v", card.Lockable, kinds(card), want)
	}
	as := card.Assistant
	if as == nil || as.Attack != r.ID || as.Hash != r.Hash || as.Agent != "client:cli:bob" || as.Person != "bob" ||
		as.Family != "openai" || as.WriterFamily != "anthropic" || len(as.Flags) != 1 || as.Note != a.Note {
		t.Fatalf("assistant %+v", as)
	}
	if fl := card.Findings[1]; fl.Detail != a.Flags[0].Why || fl.Fix != a.Flags[0].Fix || fl.Blocks {
		t.Fatalf("flag finding %+v", fl)
	}
	if card.Risk.Level != RiskHigh || !slices.Contains(card.Risk.Reasons, "the lock assistant flagged ./calc TestAdd") {
		t.Fatalf("risk %+v", card.Risk)
	}
	s := card.Summary()
	for _, w := range []string{"lock assistant: client:cli:bob for bob, model gpt-5.1 (openai); the spec's writer: model claude-sonnet-5 (anthropic)",
		"risk: the lock assistant flagged ./calc TestAdd", "fix: Add cases with negative and large numbers."} {
		if !strings.Contains(s, w) {
			t.Fatalf("summary lacks %q:\n%s", w, s)
		}
	}
	b, err := json.Marshal(card)
	if err != nil || !strings.Contains(string(b), `"assistant":{"attack":"s1-0123456789abcdef"`) {
		t.Fatalf("card JSON: %s, %v", b, err)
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
		card := f.specCheck(SpecInput{Runs: 1, Attack: &r})
		if !slices.Equal(kinds(card), c.want) || card.Risk.Level != c.level || card.Lockable != !slices.ContainsFunc(c.want, func(k string) bool { return strings.Contains(k, "!") }) {
			t.Errorf("%s vs %s: findings %v, risk %s, lockable %v", c.model, c.writer, kinds(card), card.Risk.Level, card.Lockable)
			continue
		}
		if c.detail != "" && !strings.Contains(card.Findings[0].Detail, c.detail) {
			t.Errorf("%s vs %s: %q lacks %q", c.model, c.writer, card.Findings[0].Detail, c.detail)
		}
		if c.risk != nil && !slices.Contains(card.Risk.Reasons, "the lock assistant rates it high risk: It touches money.") {
			t.Errorf("reasons %v", card.Risk.Reasons)
		}
	}
}

// An attack that doesn't hold together, is on another spec version, or
// names a fake twice stops the check before anything runs.
func TestSpecCheckBadAttack(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	other := record(t, goodAttack(), strings.Repeat("0", 64))
	tampered := record(t, goodAttack(), f.spec.SHA256)
	tampered.Hash = strings.Repeat("1", 64)
	twice := record(t, goodAttack(), f.spec.SHA256)
	for _, c := range []struct {
		in   SpecInput
		want string
	}{
		{SpecInput{Attack: &other}, "is on spec version 000000000000"},
		{SpecInput{Attack: &tampered}, "doesn't match its hash"},
		{SpecInput{Attack: &twice, Fakes: []Fake{{Name: "stub", Patch: []byte("p")}}}, "two fakes are named stub"},
	} {
		c.in.Spec, c.in.Repo = f.spec, f.repo
		_, err := Checker{TempDir: t.TempDir()}.SpecCheck(t.Context(), c.in)
		if !errors.Is(err, ErrAttack) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v, want %q", err, c.want)
		}
	}
}

func fakeNames(c *Card) []string {
	var out []string
	for _, f := range c.Fakes {
		out = append(out, f.Name)
	}
	return out
}
