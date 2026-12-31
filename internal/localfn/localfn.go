// Package localfn reads Function resources from files and makes of them, for a
// computer without a cluster, the triggers that a cluster would.
package localfn

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/functions"
)

// CheckURL refuses what the dispatcher can't send an event to.
func CheckURL(addr string) error {
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		!strings.HasPrefix(addr, "http") { // the dispatcher wants it in small letters
		return fmt.Errorf("%q isn't an http or https address with a host", addr)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%q has a port that doesn't exist", addr)
		}
	}
	return nil
}

// Files are the files that are named, and the .yaml and .yml files
// below the directories that are named, each once.
func Files(paths []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(file string) error {
		target, err := filepath.EvalSymlinks(file)
		if err != nil {
			return err
		}
		if target, err = filepath.Abs(target); err != nil {
			return err
		}
		if !seen[target] {
			seen[target] = true
			out = append(out, file)
		}
		return nil
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			if err := add(path); err != nil {
				return nil, err
			}
			continue
		}
		// os.DirFS also reads a directory that path only links to.
		err = fs.WalkDir(os.DirFS(path), ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if ext := filepath.Ext(name); d.IsDir() || ext != ".yaml" && ext != ".yml" {
				return nil
			}
			file := filepath.Join(path, filepath.FromSlash(name))
			if info, err := os.Stat(file); err != nil || info.IsDir() {
				return err // a link to nothing, or to a directory, which could go round in a circle
			}
			return add(file)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Read reads the Function resources in a file, which can have several
// parts, and passes over everything else.
func Read(file string) ([]*v1alpha1.Function, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []*v1alpha1.Function
	dec := yamlv3.NewDecoder(f)
	for part := 1; ; part++ {
		var doc yamlv3.Node
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("part %d isn't YAML: %w", part, err)
		}
		fn, err := asFunction(&doc)
		if err != nil {
			return nil, fmt.Errorf("part %d: %w", part, err)
		}
		if fn != nil {
			out = append(out, fn)
		}
	}
}

// asFunction reads a part of a file as a Function, as strictly as kubectl does:
// without a setting whose name is wrong, a function could get other events than
// its file says. It is nil for a part that is something else.
func asFunction(doc *yamlv3.Node) (*v1alpha1.Function, error) {
	if len(doc.Content) != 1 || doc.Content[0].Kind != yamlv3.MappingNode {
		return nil, nil
	}
	var is struct {
		APIVersion any `yaml:"apiVersion"`
		Kind       any `yaml:"kind"`
		Metadata   any `yaml:"metadata"`
	}
	if err := doc.Decode(&is); err != nil {
		return nil, err
	}
	version, _ := is.APIVersion.(string)
	if group, _, _ := strings.Cut(version, "/"); is.Kind != "Function" || group != v1alpha1.GroupName {
		return nil, nil
	}
	meta, _ := is.Metadata.(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" {
		return nil, errors.New("a Function without a name in its metadata")
	}
	fn := &v1alpha1.Function{}
	raw, err := yamlv3.Marshal(withoutStatus(doc.Content[0]))
	if err == nil {
		err = yaml.UnmarshalStrict(raw, fn)
	}
	if err != nil {
		return nil, fmt.Errorf("function %q: %w", name, err)
	}
	return fn, nil
}

// withoutStatus is a Function without what its file says about it on a cluster.
func withoutStatus(fn *yamlv3.Node) *yamlv3.Node {
	out := *fn
	out.Content = nil
	for i := 0; i+1 < len(fn.Content); i += 2 {
		if fn.Content[i].Value != "status" {
			out.Content = append(out.Content, fn.Content[i], fn.Content[i+1])
		}
	}
	return &out
}

// rateLimit is what the Function resource takes as spec.delivery.rateLimit.
var rateLimit = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?/(s|m|h)$`)

// Trigger is the trigger that a cluster would give the dispatcher for fn,
// but with another address. It is nil if fn has none, and an error if a
// cluster would refuse it, also without an address.
func Trigger(project, env string, fn *v1alpha1.Function, addr string) (*dispatch.FileTrigger, error) {
	if errs := validation.IsDNS1123Label(fn.Name); len(errs) > 0 {
		return nil, fmt.Errorf("a name that isn't valid: %s", errs[0])
	}
	d := fn.Spec.Delivery
	if d.MaxDeliver < 0 || d.Concurrency < 0 || d.MaxInFlight < 0 {
		return nil, errors.New("maxDeliver, concurrency and maxInFlight are at least 1")
	}
	if d.RateLimit != "" && !rateLimit.MatchString(d.RateLimit) {
		return nil, fmt.Errorf("rate limit %q: use a count per s, m or h, such as 5/s", d.RateLimit)
	}
	if _, err := functions.ParseRate(d.RateLimit); err != nil {
		return nil, err
	}
	// The cluster's maximum isn't known here.
	if err := functions.CheckTimeout(fn.Spec, math.MaxInt64); err != nil {
		return nil, err
	}
	ct, err := functions.Compile(project, env, fn.Name, fn.Spec.Trigger)
	if err != nil || ct == nil {
		return nil, err
	}
	fn.Status = v1alpha1.FunctionStatus{Trigger: ct, URL: addr}
	tr := functions.FileTrigger(fn)
	return &tr, nil
}
