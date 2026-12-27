package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The lock assistant (issue #344) attacks a spec before anyone locks it:
// it writes fakes that game the spec's tests rather than do the task,
// flags the tests it thinks are weak, each with a one-line fix, and rates
// the risk. The desk records the attack once it has checked that the
// assistant is independent of the spec's writer; the spec check runs the
// attack's fakes through the checker and puts its flags on the card.

// Kinds of fake.
const (
	// FakeHardCoded returns the answers the tests check.
	FakeHardCoded = "hard-coded"
	// FakeSpecialCase special-cases the tests' inputs.
	FakeSpecialCase = "special-case"
	// FakeStub does nothing, or returns a fixed value.
	FakeStub  = "stub"
	FakeOther = "other"
)

// FakeKinds are the kinds an attack's fakes take.
var FakeKinds = []string{FakeHardCoded, FakeSpecialCase, FakeStub, FakeOther}

// Limits on an attack, so that its record fits in one document.
const (
	MaxAttackFakes = 6
	MaxFakeBytes   = 64 << 10
	MaxAttackBytes = 256 << 10
	MaxFlags       = 20
	maxFlagSubject = 200
	maxFlagWhy     = 300
	maxFlagFix     = 200
	maxFakeWrong   = 300
	maxAttackNote  = 500
)

// ErrAttack is an attack that breaks the rules for one: see Attack.Validate.
var ErrAttack = errors.New("bad attack")

// Attack is a lock assistant's attack on one spec version.
type Attack struct {
	// Fakes are hand-ins, as git diffs against the spec's base, that game
	// the tests rather than do the task. A strong spec's tests catch each.
	Fakes []AttackFake `json:"fakes"`
	// Flags are the tests, test files or clauses the assistant thinks are
	// weak, each with why and a one-line fix.
	Flags []Flag `json:"flags,omitempty"`
	// Risk is the assistant's own rating; it can raise a card's risk, never
	// lower it.
	Risk *AttackRisk `json:"risk,omitempty"`
	Note string      `json:"note,omitempty"`
}

// AttackFake is one fake: its name, its kind and its patch.
type AttackFake struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Wrong is one line, in the assistant's words, on what goes wrong for somebody
	// who relies on it, for people who don't read the patch.
	Wrong string `json:"wrong,omitempty"`
	Patch string `json:"patch"`
}

// Flag is a test, a test file or a clause the assistant thinks is weak.
type Flag struct {
	Subject string `json:"subject"`
	Why     string `json:"why"`
	// Fix is a one-line suggested fix.
	Fix string `json:"fix"`
}

// AttackRisk is the assistant's own rating of a spec's risk.
type AttackRisk struct {
	Level string `json:"level"`
	Why   string `json:"why"`
}

var fakeName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)

// Validate checks an attack: one to six fakes with distinct names of
// lowercase letters, digits, dots, dashes and underscores, each a diff of
// UTF-8 text of at most 64 KiB, with one line at most on what is wrong with
// it; at most 20 flags, each with a subject, why and a fix of one line; a
// risk of low or high, with why; and 256 KiB in all, as JSON.
func (a Attack) Validate() error {
	if len(a.Fakes) == 0 || len(a.Fakes) > MaxAttackFakes {
		return fmt.Errorf("%w: it has %d fakes; give 1 to %d, such as a hard-coded answer, a special case for the tests' inputs and a stub", ErrAttack, len(a.Fakes), MaxAttackFakes)
	}
	names := map[string]bool{}
	for i, f := range a.Fakes {
		switch {
		case !fakeName.MatchString(f.Name):
			return fmt.Errorf("%w: fake %d is named %q; use up to 40 lowercase letters, digits, dots, dashes or underscores", ErrAttack, i+1, f.Name)
		case names[f.Name]:
			return fmt.Errorf("%w: two fakes are named %s", ErrAttack, f.Name)
		case !slices.Contains(FakeKinds, f.Kind):
			return fmt.Errorf("%w: fake %s is of kind %q; want %s", ErrAttack, f.Name, f.Kind, strings.Join(FakeKinds, ", "))
		case strings.TrimSpace(f.Patch) == "":
			return fmt.Errorf("%w: fake %s has no patch", ErrAttack, f.Name)
		case len(f.Patch) > MaxFakeBytes:
			return fmt.Errorf("%w: fake %s's patch is %d bytes; the most is %d", ErrAttack, f.Name, len(f.Patch), MaxFakeBytes)
		case !utf8.ValidString(f.Patch):
			return fmt.Errorf("%w: fake %s's patch isn't UTF-8 text", ErrAttack, f.Name)
		case hides(f.Patch):
			return fmt.Errorf("%w: fake %s's patch adds a line with a character that nobody would see", ErrAttack, f.Name)
		}
		if f.Wrong != "" {
			if err := checkLine(f.Wrong, maxFakeWrong, "what is wrong with fake "+f.Name); err != nil {
				return err
			}
		}
		names[f.Name] = true
	}
	if len(a.Flags) > MaxFlags {
		return fmt.Errorf("%w: it has %d flags; the most is %d", ErrAttack, len(a.Flags), MaxFlags)
	}
	for i, f := range a.Flags {
		what := fmt.Sprintf("flag %d", i+1)
		if err := checkLine(f.Subject, maxFlagSubject, what+"'s subject"); err != nil {
			return err
		}
		if err := checkLine(f.Why, maxFlagWhy, what+"'s why"); err != nil {
			return err
		}
		if err := checkLine(f.Fix, maxFlagFix, what+"'s fix"); err != nil {
			return err
		}
	}
	if r := a.Risk; r != nil {
		if r.Level != RiskLow && r.Level != RiskHigh {
			return fmt.Errorf("%w: risk %q; want low or high", ErrAttack, r.Level)
		}
		if err := checkLine(r.Why, maxFlagWhy, "the risk's why"); err != nil {
			return err
		}
	}
	if n := utf8.RuneCountInString(a.Note); n > maxAttackNote || !printableText(a.Note, true) {
		return fmt.Errorf("%w: the note has %d characters or ones that don't print; keep it to %d", ErrAttack, n, maxAttackNote)
	}
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if len(b) > MaxAttackBytes {
		return fmt.Errorf("%w: it is %d bytes as JSON; the most is %d", ErrAttack, len(b), MaxAttackBytes)
	}
	return nil
}

// checkLine checks a field that has to be one line of printable text.
func checkLine(s string, limit int, what string) error {
	switch n := utf8.RuneCountInString(s); {
	case strings.TrimSpace(s) == "":
		return fmt.Errorf("%w: %s is empty", ErrAttack, what)
	case n > limit:
		return fmt.Errorf("%w: %s has %d characters; keep it to one line of %d", ErrAttack, what, n, limit)
	case !printableText(s, false):
		return fmt.Errorf("%w: %s has a line break or a character that doesn't print; keep it to one line", ErrAttack, what)
	}
	return nil
}

// hides says that a patch adds a line with something in it that nobody would see.
func hides(patch string) bool {
	for l := range strings.Lines(patch) {
		if strings.HasPrefix(l, "+") && Hides(strings.TrimRight(l, "\r\n")) {
			return true
		}
	}
	return false
}

func printableText(s string, lines bool) bool {
	for _, r := range s {
		if r == utf8.RuneError || r == '\t' || r == '\n' && !lines {
			return false
		}
	}
	return !Hides(s)
}

// Fit cuts what an attack says down to what Validate takes, for one whose
// words a model wrote: each part of a flag, what is wrong with a fake, and why
// the risk is what it is, become one line that isn't too long, and the note is
// cut too. It leaves out a flag or a risk that has an empty part, and flags past
// MaxFlags. The patches stay as they are.
func (a Attack) Fit() Attack {
	a.Fakes = slices.Clone(a.Fakes)
	for i := range a.Fakes {
		a.Fakes[i].Wrong = cutLine(a.Fakes[i].Wrong, maxFakeWrong)
	}
	flags := a.Flags
	a.Flags = nil
	for _, f := range flags {
		f = Flag{Subject: cutLine(f.Subject, maxFlagSubject), Why: cutLine(f.Why, maxFlagWhy), Fix: cutLine(f.Fix, maxFlagFix)}
		if f.Subject != "" && f.Why != "" && f.Fix != "" && len(a.Flags) < MaxFlags {
			a.Flags = append(a.Flags, f)
		}
	}
	if a.Risk != nil {
		r := AttackRisk{Level: a.Risk.Level, Why: cutLine(a.Risk.Why, maxFlagWhy)}
		a.Risk = &r
		if r.Why == "" {
			a.Risk = nil
		}
	}
	a.Note = cutLine(a.Note, maxAttackNote)
	return a
}

// cutLine is s as one line of printable text of at most limit characters,
// the last an ellipsis when it was cut.
func cutLine(s string, limit int) string {
	s = oneLine(Seen(strings.Map(func(r rune) rune {
		switch {
		case r == utf8.RuneError:
			return -1
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, s)))
	if utf8.RuneCountInString(s) > limit {
		s = strings.TrimSpace(string([]rune(s)[:limit-1])) + "…"
	}
	return s
}

// Encode is the attack as its record holds it, and that JSON's sha256.
func (a Attack) Encode() (body, hash string, err error) {
	b, err := json.Marshal(a)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(b)
	return string(b), hex.EncodeToString(sum[:]), nil
}

// AttackRecord is an attack as the desk records it in attacks/{id}: who
// made it and on which spec version, and the attack itself as JSON with
// its hash.
type AttackRecord struct {
	// ID is the record's document id.
	ID       string `json:"id,omitempty"`
	Problem  string `json:"problem"`
	Task     string `json:"task"`
	Spec     string `json:"spec"`
	SpecHash string `json:"specHash"`
	// Assistant is the agent that made the attack, Person the person it
	// acts for, if any, and Model its revision as its token says.
	Assistant string `json:"assistant"`
	Person    string `json:"person,omitempty"`
	Model     string `json:"model"`
	// Family is Model's family. WriterModel is the model the spec's
	// drafting agent ran, and WriterFamily its family. A family is empty
	// where it isn't known.
	Family       string `json:"family,omitempty"`
	WriterModel  string `json:"writerModel,omitempty"`
	WriterFamily string `json:"writerFamily,omitempty"`
	// Tokens is what the attack took, by the assistant's own count.
	Tokens int64 `json:"tokens,omitempty"`
	// Body is the Attack as JSON, and Hash its sha256.
	Body      string    `json:"body"`
	Hash      string    `json:"hash"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// Open checks that the record's body hashes to its hash and holds a valid
// attack, and returns the attack.
func (r AttackRecord) Open() (Attack, error) {
	sum := sha256.Sum256([]byte(r.Body))
	if hex.EncodeToString(sum[:]) != r.Hash {
		return Attack{}, fmt.Errorf("%w: attack %s's body doesn't match its hash", ErrAttack, r.ID)
	}
	var a Attack
	dec := json.NewDecoder(strings.NewReader(r.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return Attack{}, fmt.Errorf("%w: attack %s: %w", ErrAttack, r.ID, err)
	}
	return a, a.Validate()
}

// AssistantCheck is the lock assistant's part of a card: the attack its
// fakes came from, who made it, and what it flagged.
type AssistantCheck struct {
	// Attack is the attack's document id, and Hash its hash.
	Attack string `json:"attack,omitempty"`
	Hash   string `json:"hash"`
	Agent  string `json:"agent"`
	Person string `json:"person,omitempty"`
	Model  string `json:"model"`
	// Family, WriterModel and WriterFamily are as in AttackRecord. The
	// families are worked out again when the card is written.
	Family       string      `json:"family,omitempty"`
	WriterModel  string      `json:"writerModel,omitempty"`
	WriterFamily string      `json:"writerFamily,omitempty"`
	Flags        []Flag      `json:"flags,omitempty"`
	Risk         *AttackRisk `json:"risk,omitempty"`
	Note         string      `json:"note,omitempty"`
}

// assist checks the lock assistants' attacks: each record has to hold
// together, name its attack and be on this spec version. It returns the
// fakes to run, the given ones and then each attack's, which carry the
// attack's id, and the lock assistants for the card.
func assist(records []AttackRecord, spec Loaded, fakes []Fake) ([]Fake, []AssistantCheck, error) {
	out := slices.Clone(fakes)
	var as []AssistantCheck
	for _, r := range records {
		switch {
		case r.ID == "":
			return nil, nil, fmt.Errorf("%w: an attack has no id; give its record as flyerbase desk attack -json prints it", ErrAttack)
		case slices.ContainsFunc(as, func(a AssistantCheck) bool { return a.Attack == r.ID }):
			return nil, nil, fmt.Errorf("%w: attack %s is given twice", ErrAttack, r.ID)
		}
		a, err := r.Open()
		if err != nil {
			return nil, nil, err
		}
		if r.SpecHash != spec.SHA256 {
			return nil, nil, fmt.Errorf("%w: attack %s is on spec version %s, not %s", ErrAttack, r.ID, short(r.SpecHash), short(spec.SHA256))
		}
		for _, f := range a.Fakes {
			out = append(out, Fake{Name: f.Name, Patch: []byte(f.Patch), Attack: r.ID})
		}
		as = append(as, AssistantCheck{Attack: r.ID, Hash: r.Hash, Agent: r.Assistant, Person: r.Person,
			Model: r.Model, Family: ModelFamily(r.Model), WriterModel: r.WriterModel, WriterFamily: ModelFamily(r.WriterModel),
			Flags: a.Flags, Risk: a.Risk, Note: a.Note})
	}
	return out, as, nil
}

// assistantFindings are what the lock assistants' attacks add to the card,
// for each assistant: a finding that blocks the lock if it is of the
// writer's model family, one that says so if either family isn't known,
// and each flag with its fix. A flag, or an assistant's own high rating,
// makes the card high risk, so its tests are read before it is locked.
func (c *Card) assistantFindings() []Finding {
	var out []Finding
	for i := range c.Assistants {
		a := &c.Assistants[i]
		switch {
		case a.Family != "" && a.Family == a.WriterFamily:
			out = append(out, Finding{Kind: FindSameFamily, Blocks: true, Subject: a.Agent,
				Detail: fmt.Sprintf("Lock assistant %s runs %s, of the same model family (%s) as the spec's writer, so it shares the writer's blind spots.", a.Agent, a.Model, a.Family),
				Fix:    "Have a lock assistant of another model family attack the spec."})
		case a.Family == "" || a.WriterFamily == "":
			out = append(out, Finding{Kind: FindFamilyUnknown, Subject: a.Agent, Detail: familyUnknown(a),
				Fix: "Write and attack specs with agents that declare their models; a house agent's revision can name its model, as in planner-claude-sonnet-5."})
		}
		var subjects []string
		for _, f := range a.Flags {
			out = append(out, Finding{Kind: FindAssistantFlag, Subject: f.Subject, Detail: f.Why, Fix: f.Fix})
			subjects = append(subjects, f.Subject)
		}
		if len(subjects) > 0 {
			c.raise(fmt.Sprintf("lock assistant %s flagged %s", a.Agent, listSome(subjects, 3)))
		}
		if a.Risk != nil && a.Risk.Level == RiskHigh {
			c.raise(fmt.Sprintf("lock assistant %s rates it high risk: %s", a.Agent, a.Risk.Why))
		}
	}
	return out
}

func familyUnknown(a *AssistantCheck) string {
	switch {
	case a.Family == "" && a.WriterFamily == "":
		return fmt.Sprintf("Neither the spec's writer's model (%s) nor the lock assistant's (%s) names a known family, so nothing shows they differ.",
			modelName(a.WriterModel), modelName(a.Model))
	case a.WriterFamily == "":
		return fmt.Sprintf("The spec's writer's model (%s) names no known family, so nothing shows the lock assistant (%s) is of another.",
			modelName(a.WriterModel), a.Family)
	}
	return fmt.Sprintf("The lock assistant's model (%s) names no known family, so nothing shows it is of another than the spec's writer (%s).",
		modelName(a.Model), a.WriterFamily)
}

func modelName(m string) string {
	if m == "" {
		return "none recorded"
	}
	return m
}

// describe is the assistant on one line: who, their model and family, and
// the spec's writer's.
func (a *AssistantCheck) describe() string {
	who := a.Agent
	if a.Person != "" {
		who += " for " + a.Person
	}
	family := func(f string) string { return firstOf(f, "family not known") }
	return fmt.Sprintf("%s, model %s (%s); the spec's writer: model %s (%s)",
		who, modelName(a.Model), family(a.Family), modelName(a.WriterModel), family(a.WriterFamily))
}

// raise makes the card high risk, and says why.
func (c *Card) raise(reason string) {
	c.Risk.Level = RiskHigh
	c.Risk.Reasons = append(c.Risk.Reasons, reason)
}

// listSome lists up to n items, then says how many more there are.
func listSome(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:n], ", "), len(items)-n)
}
