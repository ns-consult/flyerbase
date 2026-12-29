package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// rulesQuestion is a line of a file with questions.
type rulesQuestion struct {
	line              int
	text              string // as it is there, without the spaces around it
	yes               bool   // the answer that is expected
	who, action, what string
	change            askedChange // what stands behind with
	about             askedFile   // or that, about a file
	wrong             string      // why it isn't a question, if it isn't one
}

// rulesTest asks a ruleset all questions of a file, and prints those that
// don't come out as expected and, if asked to, the policies that no other
// question touches.
func rulesTest(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	entities := fs.String("entities", "", "JSON array of entities ({type,id,properties,parents})")
	names := fs.Bool("coverage", false, "name the policies that decided none of the answers")
	owners := fs.String("owner-folders", "users", ownerFoldersUsage)
	var least percentage
	fs.Var(&least, "min-coverage", "fail if less than this percent of the policies decided an answer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || *entities == "" {
		fs.Usage()
		return errors.New("want -entities FILE, and then DIR QUESTIONS")
	}
	name := fs.Arg(1)
	raw, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	questions := rulesQuestions(string(raw))
	if len(questions) == 0 {
		return fmt.Errorf("%s has no question in it", name)
	}
	asker, err := newRulesAsker(fs.Arg(0), *entities)
	if err != nil {
		return err
	}
	asker.owners = strings.Split(*owners, ",")
	failed, touched := 0, map[string]bool{}
	for _, q := range questions {
		said := q.wrong
		if said == "" {
			var by []string
			if said, by = asker.compare(q); said == "" {
				for _, policy := range by {
					touched[policy] = true
				}
				continue
			}
		}
		failed++
		if _, err := fmt.Fprintf(stdout, "%s:%d: %s\n  %s\n", name, q.line, q.text, said); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "%d of %d as expected\n", len(questions)-failed, len(questions)); err != nil {
		return err
	}
	all, missed := 0, []string(nil)
	for policy := range asker.rs.Policies.All() {
		if all++; !touched[string(policy)] {
			missed = append(missed, string(policy))
		}
	}
	covered := all - len(missed)
	if *names {
		slices.Sort(missed)
		if err := printCoverage(stdout, covered, all, missed); err != nil {
			return err
		}
	}
	var problems []string
	if failed > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d in %s not as expected", failed, len(questions), name))
	}
	if !least.reached(covered, all) {
		problems = append(problems, fmt.Sprintf("%d of %d policies decided an answer, less than -min-coverage %s", covered, all, &least))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, ", and "))
	}
	return nil
}

// printCoverage prints how many policies decided an answer, and those that
// didn't.
func printCoverage(stdout io.Writer, covered, all int, missed []string) error {
	text := fmt.Sprintf("%d of %d policies decided an answer", covered, all)
	if len(missed) > 0 {
		text += ", not these:"
	}
	for _, policy := range missed {
		text += "\n  " + strconv.Quote(policy)
	}
	_, err := fmt.Fprintln(stdout, text)
	return err
}

// percentage is a flag with a number from 0 to 100.
type percentage struct {
	text  string
	value *big.Rat
}

func (p *percentage) String() string { return p.text }

func (p *percentage) Set(text string) error {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || !(f >= 0 && f <= 100) { // NaN is neither
		return errors.New("want a number from 0 to 100")
	}
	// The number as it is written: 57.3 is no float64, and the nearest one is
	// a little more or less.
	exact, _ := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64))
	p.text, p.value = text, exact
	return nil
}

// reached reports whether n of all is at least this percentage.
func (p *percentage) reached(n, all int) bool {
	if p.value == nil || all == 0 {
		return true
	}
	return big.NewRat(int64(n)*100, int64(all)).Cmp(p.value) >= 0
}

// compare asks q, and says what came out if that isn't what is expected. If it
// is, it gives the policies that the answer comes from.
func (a *rulesAsker) compare(q rulesQuestion) (said string, by []string) {
	expected := "no"
	if q.yes {
		expected = "yes"
	}
	var d rules.Decision
	err := q.change.fits(a.dir, q.action)
	if err == nil {
		d, err = a.ask(q.who, q.action, q.what, q.change, q.about)
	}
	switch {
	case err != nil:
		// It has one line, whatever the error looks like.
		return fmt.Sprintf("expected %s, got no answer: %s", expected, oneLine(err)), nil
	case d.Allow != q.yes:
		return fmt.Sprintf("expected %s, got %s", expected, inWords(d)), nil
	}
	return "", d.Reasons
}

// oneLine is what err says, without line breaks.
func oneLine(err error) string { return strings.ReplaceAll(err.Error(), "\n", " ") }

// rulesQuestions reads the lines of a file, all but the empty ones and those
// with only a comment.
func rulesQuestions(file string) (questions []rulesQuestion) {
	n := 0
	for text := range strings.SplitSeq(strings.TrimPrefix(file, "\ufeff"), "\n") {
		n++
		text = strings.Trim(strings.TrimSuffix(text, "\r"), " \t")
		q := rulesQuestion{line: n, text: text}
		words, change, about, err := rulesWordsWith(text)
		switch {
		case err != nil:
			q.wrong = err.Error()
		case len(words) == 0:
			continue
		case words[0] != "yes" && words[0] != "no":
			q.wrong = "not a question: it doesn't begin with yes or no"
		case len(words) != 4:
			q.wrong = fmt.Sprintf("not a question: it has %d words, not yes or no, WHO, ACTION and WHAT. One with a space in it goes in double quotes", len(words))
		default:
			q.yes, q.who, q.action, q.what, q.change, q.about = words[0] == "yes", words[1], words[2], words[3], change, about
		}
		questions = append(questions, q)
	}
	return questions
}

// rulesWordsWith splits a line into its words, and reads the change that it ends
// with if the word after a question's four is with.
func rulesWordsWith(line string) (words []string, change askedChange, about askedFile, err error) {
	rest := line
	for len(words) < 5 {
		word, after, ok, err := rulesWord(rest)
		if err != nil {
			return nil, change, about, err
		}
		if !ok {
			return words, change, about, nil
		}
		words, rest = append(words, word), after
	}
	if words[4] == "with" && (words[0] == "yes" || words[0] == "no") {
		if strings.HasPrefix(words[3], storageObject+"::") {
			about, err = rulesFile(rest)
		} else {
			change, err = rulesChange(words[2], rest)
		}
		return words[:4], change, about, err
	}
	words, err = rulesWords(line)
	return words, change, about, err
}

// rulesFile reads what stands behind with in a question about a file.
func rulesFile(text string) (about askedFile, err error) {
	words, err := rulesWords(text)
	if err != nil {
		return about, err
	}
	if len(words) != 2 {
		return about, errors.New("not a question: want the size and the type of the file after with, such as 2048 image/png")
	}
	if err := about.setSize(words[0]); err != nil {
		return about, fmt.Errorf("not a question: %q is no size: %w", words[0], err)
	}
	return about, about.setType(words[1])
}

// rulesChange reads what stands behind with in a question about action.
func rulesChange(action, text string) (change askedChange, err error) {
	if action != "update" && action != "create" {
		return change, fmt.Errorf("not a question: with says what an update or a create does, and the action is %q", action)
	}
	text = strings.TrimLeft(text, " \t")
	if text == "" || text[0] == '#' {
		return change, errors.New("not a question: nothing stands after with, which wants the fields of an update or the document of a create")
	}
	if action == "update" {
		var list string
		if list, text, _, err = rulesWord(text); err != nil {
			return change, err
		}
		if err := change.addFields(list); err != nil {
			return change, fmt.Errorf("not a question: want a list of fields after with: %s", oneLine(err))
		}
	} else {
		// The document ends where its JSON does, whatever its texts have in them.
		dec := json.NewDecoder(strings.NewReader(text))
		var document json.RawMessage
		if err := dec.Decode(&document); err != nil {
			return change, fmt.Errorf("not a question: want a JSON object after with: %s", oneLine(err))
		}
		if err := change.setDocument(string(document)); err != nil {
			return change, fmt.Errorf("not a question: %s", oneLine(err))
		}
		text = text[dec.InputOffset():]
		if text != "" && text[0] != ' ' && text[0] != '\t' {
			return change, errors.New("not a question: there is no space after the document")
		}
	}
	if text = strings.TrimLeft(text, " \t"); text != "" && text[0] != '#' {
		return change, errors.New("not a question: only a comment can follow the change. A list of fields with a space in it goes in double quotes")
	}
	return change, nil
}

// rulesWords splits a line at its spaces and tabs. A word in double quotes is a
// JSON string, and one that begins with # a comment, up to the end.
func rulesWords(line string) (words []string, err error) {
	for {
		word, rest, ok, err := rulesWord(line)
		if err != nil {
			return nil, err
		}
		if !ok {
			return words, nil
		}
		words, line = append(words, word), rest
	}
}

// rulesWord gives the first word of a line and what stands behind it. It isn't ok if
// the line has none.
func rulesWord(line string) (word, rest string, ok bool, err error) {
	line = strings.TrimLeft(line, " \t")
	if line == "" || line[0] == '#' {
		return "", "", false, nil
	}
	if line[0] != '"' {
		end := strings.IndexAny(line, " \t")
		if end < 0 {
			end = len(line)
		}
		return line[:end], line[end:], true, nil
	}
	end := 1
	for end < len(line) && line[end] != '"' {
		if line[end] == '\\' {
			end++
		}
		end++
	}
	if end >= len(line) {
		return "", "", false, errors.New("not a question: a double quote has no other at the end of its word")
	}
	if err := json.Unmarshal([]byte(line[:end+1]), &word); err != nil {
		return "", "", false, fmt.Errorf("not a question: %s is no JSON string: %w", line[:end+1], err)
	}
	rest = line[end+1:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", "", false, errors.New("not a question: there is no space after a word in double quotes")
	}
	return word, rest, true, nil
}
