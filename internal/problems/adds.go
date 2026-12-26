package problems

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// ErrNotAdded means that a version of a task's tests does more than add to an
// earlier one.
var ErrNotAdded = errors.New("it changes more than it adds")

// AddsTo says why a version of a task's spec does more than add tests to an
// earlier one, was, or adds none. It may bring more test files, more tests that
// must pass, more packages that must keep passing, and more that its clauses say
// or name. Everything else has to stay as it was: whatever passes it then also
// does what the earlier one asked for.
func (l Loaded) AddsTo(was Loaded) error {
	no := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrNotAdded}, args...)...)
	}
	if !reflect.DeepEqual(l.TypeMeta, was.TypeMeta) || !reflect.DeepEqual(l.Metadata, was.Metadata) {
		return no("metadata has to stay as it is in the version that it adds to")
	}
	now, old := l.Spec, was.Spec
	// What may grow is compared by itself, and the rest field by field, so that a
	// field that a spec gets later can't change unnoticed.
	now.Brief.DoneWhen, old.Brief.DoneWhen = nil, nil
	now.Tests.Files, old.Tests.Files = nil, nil
	now.Tests.MustPass, old.Tests.MustPass = nil, nil
	now.Tests.KeepPassing, old.Tests.KeepPassing = nil, nil
	if changed := differs(reflect.ValueOf(now), reflect.ValueOf(old), "spec"); len(changed) > 0 {
		return no("%s has to stay as it is in the version that it adds to", strings.Join(changed, ", "))
	}
	for _, c := range was.Spec.Brief.DoneWhen {
		i := slices.IndexFunc(l.Spec.Brief.DoneWhen, func(x Clause) bool { return x.ID == c.ID })
		if i < 0 || l.Spec.Brief.DoneWhen[i].Text != c.Text || !within(c.Tests, l.Spec.Brief.DoneWhen[i].Tests) {
			return no("clause %s has to stay in spec.brief.doneWhen, with the tests that it names", c.ID)
		}
	}
	for _, f := range was.Spec.Tests.Files {
		if !slices.ContainsFunc(l.Spec.Tests.Files, func(x LockedFile) bool {
			return x.Path == f.Path && x.SHA256 == f.SHA256 && x.Replaces == f.Replaces && reflect.DeepEqual(x.Drops, f.Drops)
		}) {
			return no("%s has to stay in spec.tests.files as it is; put more tests in a file of their own", f.Path)
		}
	}
	for _, f := range l.Added(was) {
		if f.Replaces != "" {
			return no("%s takes the place of a file that the repository has; put more tests in a file of their own", f.Path)
		}
	}
	for _, m := range was.Spec.Tests.MustPass {
		for _, name := range m.Tests {
			if !slices.ContainsFunc(l.Spec.Tests.MustPass, func(x PackageTests) bool { return x.Package == m.Package && slices.Contains(x.Tests, name) }) {
				return no("%s in %s has to stay in spec.tests.mustPass", name, m.Package)
			}
		}
	}
	for _, p := range was.Spec.Tests.KeepPassing {
		if !slices.Contains(l.Spec.Tests.KeepPassing, p) {
			return no("%s has to stay in spec.tests.keepPassing", p)
		}
	}
	if len(l.Added(was)) == 0 {
		return fmt.Errorf("%w: it brings no test file that the version it adds to doesn't have", ErrNotAdded)
	}
	return nil
}

// Added are the locked files of l that was, an earlier version, doesn't have.
func (l Loaded) Added(was Loaded) []LockedFile {
	return slices.DeleteFunc(slices.Clone(l.Spec.Tests.Files), func(f LockedFile) bool {
		return slices.ContainsFunc(was.Spec.Tests.Files, func(x LockedFile) bool { return x.Path == f.Path })
	})
}

// within says that every one of xs is in ys.
func within(xs, ys []string) bool {
	return !slices.ContainsFunc(xs, func(x string) bool { return !slices.Contains(ys, x) })
}

// differs names the fields in which two values of a struct type differ, as a spec
// file spells them, each after the path that leads to it.
func differs(x, y reflect.Value, path string) []string {
	var out []string
	for i := range x.NumField() {
		f, a, b := x.Type().Field(i), x.Field(i), y.Field(i)
		if reflect.DeepEqual(a.Interface(), b.Interface()) {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if at := path + "." + name; a.Kind() == reflect.Struct {
			out = append(out, differs(a, b, at)...)
		} else {
			out = append(out, at)
		}
	}
	return out
}
