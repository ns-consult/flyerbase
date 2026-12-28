package problems

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// ItemFile is the name of the file that asks for something of a problem, in
// the directory of the task that comes of it: TasksDir/<problem>/<task>/item.md.
// Whoever writes the task's tests puts its spec file beside it, or publishes
// it to the desk without one.
const ItemFile = "item.md"

// MaxWants is the most characters in what an item asks for, as its contract
// says.
const MaxWants = 4000

// ErrItem marks an item that the desk can't take.
var ErrItem = errors.New("item")

// Item is what a person wants of a problem, in their own words. It becomes a
// task that has no tests yet.
type Item struct {
	// Title is the item in a few words.
	Title string
	// Wants says what should be true once it is done.
	Wants string
	// AskedBy is the person whose idea it was, and Idea that idea, if it came of one.
	AskedBy, Idea string
}

// heading is what makes a line a heading in Markdown.
var heading = regexp.MustCompile(`^#{1,6}[ \t]+`)

// ParseItem reads an item's file: its title on the first line, as a heading
// or not, and below that what it asks for. file names it.
func ParseItem(file string, b []byte) (Item, error) {
	text := strings.TrimPrefix(string(b), "\uFEFF") // some editors on Windows put one there
	title, wants, _ := strings.Cut(strings.TrimSpace(text), "\n")
	it, err := NewItem(heading.ReplaceAllString(title, ""), wants)
	if err != nil {
		return Item{}, fmt.Errorf("%s: %w", file, err)
	}
	return it, nil
}

// NewItem makes an item of what a person typed, without the spaces around
// it, if the desk can take it.
func NewItem(title, wants string) (Item, error) {
	it := Item{Title: strings.TrimSpace(title), Wants: strings.TrimSpace(strings.ReplaceAll(wants, "\r\n", "\n"))}
	if err := it.check(); err != nil {
		return Item{}, fmt.Errorf("%w: %w", ErrItem, err)
	}
	return it, nil
}

func (it Item) check() error {
	// JSON has no way to say what isn't UTF-8, and the desk's store none for NUL.
	for _, s := range []string{it.Title, it.Wants} {
		if err := storable(s, MaxSpecBytes); err != nil {
			return err
		}
	}
	switch n := utf8.RuneCountInString(it.Wants); {
	case it.Title == "":
		return errors.New("it has no title: say in a few words what you want")
	case it.Wants == "":
		return errors.New("it is only a title: say what should be true once it is done, in a sentence or two")
	case n > MaxWants:
		return fmt.Errorf("it is %d characters: keep it to %d, or make several items of it", n, MaxWants)
	case Hides(it.Wants):
		return errors.New("it has a control character or an invisible one, which nobody would see")
	}
	return checkField("its title", it.Title, MaxTitle)
}

// LoadItem reads the item in a task directory of the repository at repo, or
// none if the directory has no item file.
func LoadItem(repo, dir string) (*Item, error) {
	if !taskDirRE.MatchString(dir) {
		return nil, fmt.Errorf("%w: %q is not a task directory: want %s/<problem>/<task>", ErrItem, dir, TasksDir)
	}
	name := path.Join(dir, ItemFile)
	b, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(name)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	it, err := ParseItem(name, b)
	if err == nil {
		err = CheckTaskName(path.Base(dir))
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// maxNameWords is how long the name that TaskName makes can get. A number
// that tells it from another one still fits behind it.
const maxNameWords = 48

// TaskName makes a task's name of a title: its words in lowercase, without
// accents and with dashes between them. A title without a letter or a digit
// that a name can have gives "item".
func TaskName(title string) string {
	var words []string
	var w strings.Builder
	end := func() {
		if w.Len() > 0 {
			words = append(words, w.String())
			w.Reset()
		}
	}
	for _, r := range norm.NFD.String(strings.ToLower(title)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			w.WriteRune(r)
		case unicode.Is(unicode.Mn, r), r == '\'', r == '’':
			// An accent of the letter before it, or the apostrophe in "doesn't".
		default:
			end()
		}
	}
	end()
	name := ""
	for _, word := range words {
		switch {
		case name == "":
			name = word[:min(len(word), maxNameWords)]
		case len(name)+1+len(word) > maxNameWords:
			return name
		default:
			name += "-" + word
		}
	}
	if name == "" {
		return "item"
	}
	return name
}

// CheckTaskName checks a task's name.
func CheckTaskName(name string) error {
	if len(name) > 63 || !nameRE.MatchString(name) {
		return fmt.Errorf("%q is not a task's name: want at most 63 lowercase letters, digits and dashes", name)
	}
	return nil
}
