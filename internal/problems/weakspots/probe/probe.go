// Package probe is what weakspots adds to the code it looks at, for a run of
// its tests: See notes what the code's variables ever hold, Enter who calls a
// function, and Off and Zero switch on one small mistake. The code under test
// gets this file as a package of its own module, so it uses nothing but the
// standard library.
package probe

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// The variables that tell a test binary what to do. Without them the package
// does nothing.
const (
	// DirEnv names the directory that the notes go to, and ModuleEnv the
	// module whose own types and functions they are about.
	DirEnv    = "FLYERBASE_WEAKSPOTS_DIR"
	ModuleEnv = "FLYERBASE_WEAKSPOTS_MODULE"
	// MistakeEnv is the number of the mistake that is on. Nothing is noted
	// then.
	MistakeEnv = "FLYERBASE_WEAKSPOTS_MISTAKE"
)

// The files in that directory, one of each for a process that notes
// something of the kind.
const (
	SeenFiles    = "seen-"    // Shapes, one in a line
	EnteredFiles = "entered-" // the lines that call a function, the nearest first, with tabs between
	AskedFiles   = "asked-"   // the numbers of the mistakes that could have been on
)

// What a Shape is of.
const (
	OfValue  = "value"  // a string, a number or a bool
	OfLength = "length" // how many entries a list or a map has
	OfType   = "type"   // the type in an interface
	OfNil    = "nil"    // whether a pointer or an interface is nil: Nil or Set
)

// The values of a Shape of OfNil.
const (
	Nil = "nil"
	Set = "set"
)

// Shape is all that one place of a variable ever held: the variable itself,
// a field of it, an entry of a list.
type Shape struct {
	// Where is the place, as "ids", "env.Session.ID", "ids[]" for the entries
	// of a list, "data{}" for the values of a map and "data{key}" for its keys.
	Where string `json:"where"`
	Of    string `json:"of"`
	// Values are the first MaxValues that differ, as text, and Kinds what they
	// are: string, number or bool. More says that there were others.
	Values []string `json:"values"`
	Kinds  []string `json:"kinds"`
	More   bool     `json:"more,omitempty"`
	// Min and Max are the bounds of a number, a length, or the number of
	// characters in a string.
	Min float64 `json:"min"`
	Max float64 `json:"max"`
	// Chars are the characters that the strings have: a-z, A-Z and 0-9 as a
	// class, others in ASCII as they are, and one class for the rest.
	Chars []string `json:"chars,omitempty"`
}

const (
	// MaxValues is how many values a Shape lists.
	MaxValues = 5
	// NonASCII is the class of characters outside ASCII.
	NonASCII = "non-ASCII"

	maxCalls   = 5000 // of one See or Enter, after which it looks no more
	maxCallers = 32   // of one Enter
	maxDepth   = 6    // of fields and pointers
	maxEntries = 64   // of one list or map
	maxText    = 80   // bytes of a value that a Shape keeps
	slot       = 4096 // bytes of the file that a Shape has to itself
	maxHeap    = 1 << 30
)

// noted is what this process has noted so far.
var noted = struct {
	sync.Mutex
	files  map[string]*os.File // by the start of their names
	calls  map[string]int      // of See and Enter, by place
	shapes map[string]*Shape
	slots  map[string]int64
	stacks map[[maxCallers]uintptr]bool
	asked  map[int]bool
}{
	files: map[string]*os.File{}, calls: map[string]int{}, shapes: map[string]*Shape{}, slots: map[string]int64{},
	stacks: map[[maxCallers]uintptr]bool{}, asked: map[int]bool{},
}

var (
	module = os.Getenv(ModuleEnv)
	// mistake is the number of the one that is on, or 0.
	mistake = theMistake()
	noting  = os.Getenv(DirEnv) != "" && mistake == 0
)

// See notes what the variable that p points to holds now. where names it,
// and the function it is in.
func See(where string, p interface{}) {
	if !noting {
		return
	}
	noted.Lock()
	defer noted.Unlock()
	if noted.calls[where] == maxCalls {
		return
	}
	noted.calls[where]++
	// A value that is half set, or that something else changes, is no reason
	// for the test to fail.
	defer func() { _ = recover() }()
	look(where, reflect.ValueOf(p).Elem(), nil)
}

// look notes v, and what is in it. above are the structs it is in.
func look(where string, v reflect.Value, above []reflect.Type) {
	switch v.Kind() {
	case reflect.Bool:
		note(where, OfValue, "bool", strconv.FormatBool(v.Bool()), 0, nil)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		note(where, OfValue, "number", strconv.FormatInt(v.Int(), 10), float64(v.Int()), nil)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		note(where, OfValue, "number", strconv.FormatUint(v.Uint(), 10), float64(v.Uint()), nil)
	case reflect.Float32, reflect.Float64:
		note(where, OfValue, "number", strconv.FormatFloat(v.Float(), 'g', -1, 64), v.Float(), nil)
	case reflect.String:
		s := v.String()
		note(where, OfValue, "string", s, float64(len([]rune(s))), classes(s))
	case reflect.Slice, reflect.Array:
		note(where, OfLength, "number", strconv.Itoa(v.Len()), float64(v.Len()), nil)
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return // bytes say nothing one by one
		}
		for i := 0; i < min(v.Len(), maxEntries); i++ {
			look(where+"[]", v.Index(i), above)
		}
	case reflect.Map:
		note(where, OfLength, "number", strconv.Itoa(v.Len()), float64(v.Len()), nil)
		it := v.MapRange()
		for i := 0; i < maxEntries && it.Next(); i++ {
			look(where+"{key}", it.Key(), above)
			look(where+"{}", it.Value(), above)
		}
	case reflect.Interface:
		if v.Type() == errorType {
			return // the tests know best when something goes wrong
		}
		if !isSet(where, v) {
			return
		}
		e := v.Elem()
		note(where, OfType, "type", e.Type().String(), 0, nil)
		look(where, e, above)
	case reflect.Pointer:
		if isSet(where, v) {
			look(where, v.Elem(), above)
		}
	case reflect.Struct:
		t := v.Type()
		// A type that has itself in it, such as a tree, says the same all the
		// way down.
		if len(above) == maxDepth || slices.Contains(above, t) {
			return
		}
		in := append(slices.Clone(above), t)
		ours, locks := own(t), guarded(t)
		for i := 0; i < t.NumField(); i++ {
			// What another module keeps to itself is its business, and what is
			// behind a lock may change while this reads it.
			if f := t.Field(i); f.IsExported() || ours && !locks {
				look(where+"."+f.Name, v.Field(i), in)
			}
		}
	default: // a function or a channel
	}
}

// isSet notes whether a pointer or an interface is nil.
func isSet(where string, v reflect.Value) bool {
	is := Set
	if v.IsNil() {
		is = Nil
	}
	note(where, OfNil, "nil", is, 0, nil)
	return is == Set
}

var errorType = reflect.TypeOf((*error)(nil)).Elem()

// own reports whether a type is the module's own.
func own(t reflect.Type) bool {
	return t.PkgPath() == "" || t.PkgPath() == module || strings.HasPrefix(t.PkgPath(), module+"/")
}

// guarded reports whether a struct has a lock in it.
func guarded(t reflect.Type) bool {
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i).Type; f.PkgPath() == "sync" && strings.HasSuffix(f.Name(), "Mutex") {
			return true
		}
	}
	return false
}

// classes lists what characters s has.
func classes(s string) []string {
	var out []string
	for _, r := range s {
		c := string(r)
		switch {
		case r >= 'a' && r <= 'z':
			c = "a-z"
		case r >= 'A' && r <= 'Z':
			c = "A-Z"
		case r >= '0' && r <= '9':
			c = "0-9"
		case r > unicode.MaxASCII:
			c = NonASCII
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// note adds a value to its place's shape, and writes the shape if it changed.
func note(where, of, kind, value string, size float64, chars []string) {
	key := of + " " + where
	s := noted.shapes[key]
	changed := s == nil
	if math.IsNaN(size) || math.IsInf(size, 0) {
		size = 0 // JSON has no number for it, and it is among the values
		if s != nil {
			size = s.Min
		}
	}
	if changed {
		s = &Shape{Where: where, Of: of, Min: size, Max: size}
		noted.shapes[key], noted.slots[key] = s, int64(len(noted.slots))
	}
	if len(value) > maxText {
		value = strings.ToValidUTF8(value[:maxText], "") + "…"
	}
	changed = s.Add(&Shape{Values: []string{value}, Kinds: []string{kind}, Min: size, Max: size, Chars: chars}) || changed
	if changed {
		write(key, s)
	}
}

// Add has s cover o too, and reports whether it didn't.
func (s *Shape) Add(o *Shape) bool {
	changed := false
	add := func(to *[]string, limit int, vs []string) (left bool) {
		for _, v := range vs {
			switch {
			case slices.Contains(*to, v):
			case limit > 0 && len(*to) == limit:
				left = true
			default:
				*to, changed = append(*to, v), true
			}
		}
		return left
	}
	if left := add(&s.Values, MaxValues, o.Values); (left || o.More) && !s.More {
		s.More, changed = true, true
	}
	add(&s.Kinds, 0, o.Kinds)
	add(&s.Chars, 0, o.Chars)
	if o.Min < s.Min {
		s.Min, changed = o.Min, true
	}
	if o.Max > s.Max {
		s.Max, changed = o.Max, true
	}
	return changed
}

// write puts a shape in its place in the file, over what it was before. A
// test binary can end at any time, and then the file has all there is.
func write(key string, s *Shape) {
	b, err := json.Marshal(s)
	if err != nil || len(b) >= slot {
		return
	}
	line := []byte(strings.Repeat(" ", slot-1) + "\n")
	copy(line, b)
	if f := file(SeenFiles); f != nil {
		_, _ = f.WriteAt(line, noted.slots[key]*slot)
	}
}

// file is this process's own file of a kind, or nil if there can't be one.
func file(kind string) *os.File {
	f, ok := noted.files[kind]
	if !ok {
		f, _ = os.CreateTemp(os.Getenv(DirEnv), kind+"*")
		noted.files[kind] = f
	}
	return f
}

// Enter notes the lines of the module that the call of the function it is in
// came from. where names that function.
func Enter(where string) {
	if !noting {
		return
	}
	noted.Lock()
	defer noted.Unlock()
	if noted.calls[where] == maxCalls {
		return
	}
	noted.calls[where]++
	var stack [maxCallers]uintptr
	n := runtime.Callers(2, stack[:])
	if noted.stacks[stack] {
		return
	}
	noted.stacks[stack] = true
	var lines []string
	for frames, more := runtime.CallersFrames(stack[:n]), true; more; {
		var f runtime.Frame
		if f, more = frames.Next(); f.Function == module || strings.HasPrefix(f.Function, module+"/") || strings.HasPrefix(f.Function, module+".") {
			lines = append(lines, f.File+":"+strconv.Itoa(f.Line))
		}
	}
	if f := file(EnteredFiles); f != nil {
		_, _ = f.WriteString(strings.Join(lines, "\t") + "\n")
	}
}

func theMistake() int {
	n, _ := strconv.Atoi(os.Getenv(MistakeEnv))
	if n > 0 {
		go watch()
	}
	return n
}

// watch ends the process before a mistake that never stops takes all of the
// machine's memory.
func watch() {
	for {
		time.Sleep(50 * time.Millisecond)
		var m runtime.MemStats
		if runtime.ReadMemStats(&m); m.HeapAlloc > maxHeap {
			_, _ = os.Stderr.WriteString("weak-spots: stopped, this takes too much memory\n")
			os.Exit(3)
		}
	}
}

// Off reports whether mistake n is on.
func Off(n int) bool {
	if noting {
		ask(n)
	}
	return n == mistake
}

// Zero is v, or nothing if mistake n is on.
func Zero[T any](n int, v T) T {
	if Off(n) {
		return *new(T)
	}
	return v
}

// ask notes that the code gets to a place where mistake n would change it.
func ask(n int) {
	noted.Lock()
	defer noted.Unlock()
	if noted.asked[n] {
		return
	}
	noted.asked[n] = true
	if f := file(AskedFiles); f != nil {
		_, _ = f.WriteString(strconv.Itoa(n) + "\n")
	}
}
