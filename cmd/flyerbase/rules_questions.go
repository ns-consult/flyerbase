package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// rulesQuestion is a line of a file with questions.
type rulesQuestion struct {
	line              int
	text              string // as it is there, without the spaces around it
	yes               bool   // the answer that is expected
	who, action, what string
	wrong             string // why it isn't a question, if it isn't one
}

// rulesTest asks a ruleset all questions of a file, and prints those that
// don't come out as expected.
func rulesTest(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	entities := fs.String("entities", "", "JSON array of entities ({type,id,properties,parents})")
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
	failed := 0
	for _, q := range questions {
		said := q.wrong
		if said == "" {
			said = asker.compare(q)
		}
		if said == "" {
			continue
		}
		failed++
		if _, err := fmt.Fprintf(stdout, "%s:%d: %s\n  %s\n", name, q.line, q.text, said); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "%d of %d as expected\n", len(questions)-failed, len(questions)); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d in %s not as expected", failed, len(questions), name)
	}
	return nil
}

// compare asks q, and says what came out if that isn't what is expected.
func (a *rulesAsker) compare(q rulesQuestion) string {
	expected := "no"
	if q.yes {
		expected = "yes"
	}
	d, err := a.ask(q.who, q.action, q.what, askedChange{})
	switch {
	case err != nil:
		// It has one line, whatever the error looks like.
		return fmt.Sprintf("expected %s, got no answer: %s", expected, strings.Join(strings.Split(err.Error(), "\n"), " "))
	case d.Allow != q.yes:
		return fmt.Sprintf("expected %s, got %s", expected, inWords(d))
	}
	return ""
}

// rulesQuestions reads the lines of a file, all but the empty ones and those
// with only a comment.
func rulesQuestions(file string) (questions []rulesQuestion) {
	n := 0
	for text := range strings.SplitSeq(strings.TrimPrefix(file, "\ufeff"), "\n") {
		n++
		text = strings.Trim(strings.TrimSuffix(text, "\r"), " \t")
		words, err := rulesWords(text)
		q := rulesQuestion{line: n, text: text}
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
			q.yes, q.who, q.action, q.what = words[0] == "yes", words[1], words[2], words[3]
		}
		questions = append(questions, q)
	}
	return questions
}

// rulesWords splits a line at its spaces and tabs. A word in double quotes is a
// JSON string, and one that begins with # a comment, up to the end.
func rulesWords(line string) (words []string, err error) {
	for {
		line = strings.TrimLeft(line, " \t")
		if line == "" || line[0] == '#' {
			return words, nil
		}
		if line[0] != '"' {
			end := strings.IndexAny(line, " \t")
			if end < 0 {
				end = len(line)
			}
			words, line = append(words, line[:end]), line[end:]
			continue
		}
		end := 1
		for end < len(line) && line[end] != '"' {
			if line[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(line) {
			return nil, errors.New("not a question: a double quote has no other at the end of its word")
		}
		var word string
		if err := json.Unmarshal([]byte(line[:end+1]), &word); err != nil {
			return nil, fmt.Errorf("not a question: %s is no JSON string: %w", line[:end+1], err)
		}
		words, line = append(words, word), line[end+1:]
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			return nil, errors.New("not a question: there is no space after a word in double quotes")
		}
	}
}
