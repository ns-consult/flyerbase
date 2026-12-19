// Package preview plans preview environments for a pull request (issue
// #92). A preview is a copy of each Function the pull request changes,
// built from the pull request's head commit, with no trigger: the
// dispatcher never delivers production events to it, and it takes no
// production traffic. `flyerbase replay` then sends it recorded events as
// dry runs next to the stable Function. Deleting the Functions labeled
// with the pull request tears the preview down.
package preview

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Labels on preview Functions.
const (
	// LabelPreview is "pr-{n}"; select on it to tear a preview down.
	LabelPreview = "flyerbase.dev/preview"
	// LabelPreviewOf names the Function a preview copies.
	LabelPreviewOf = "flyerbase.dev/preview-of"
)

// maxName keeps "{name}-pr{n}" a valid Knative Service name: Knative adds
// suffixes such as "-00001-deployment" to it, and the result must fit a
// 63-character label.
const maxName = 40

// Preview is one Function's preview and what a replay needs to compare it
// with the stable Function.
type Preview struct {
	Of        string            `json:"of"`
	Namespace string            `json:"namespace"`
	Function  v1alpha1.Function `json:"function"`
	// Trigger is the stable Function's trigger in the dispatcher config.
	Trigger string `json:"trigger,omitempty"`
	// StableURL and PreviewURL are the cluster-local addresses.
	StableURL  string `json:"stableUrl"`
	PreviewURL string `json:"previewUrl"`
}

// Options selects what to preview.
type Options struct {
	PR  int
	SHA string
	// Repo is the pull request's repository, such as
	// https://github.com/acme/app; only Functions built from it are previewed.
	Repo string
	// Changed are the paths the pull request changes, relative to the
	// repository root. A Function is previewed when one is under its
	// source path.
	Changed []string
	// All previews every Function built from Repo, changed or not.
	All bool
	// Archive, if set, makes each preview build from a .tar.gz of its
	// function directory at this URL instead of from Git, for clusters that
	// can't fetch the repository (CI uploads the archive). {name} is the
	// Function's name and {dir} the last element of its source path.
	Archive string
}

// Name is the preview Function's name.
func Name(of string, pr int) string {
	suffix := fmt.Sprintf("-pr%d", pr)
	if len(of)+len(suffix) > maxName {
		of = strings.TrimRight(of[:maxName-len(suffix)], "-")
	}
	return of + suffix
}

// Selector selects every preview Function of a pull request.
func Selector(pr int) string { return fmt.Sprintf("%s=pr-%d", LabelPreview, pr) }

// Plan returns the previews for a pull request, in the order of fns.
func Plan(fns []v1alpha1.Function, o Options) ([]Preview, error) {
	if o.PR <= 0 {
		return nil, fmt.Errorf("preview: pull request number %d", o.PR)
	}
	if o.SHA == "" {
		return nil, fmt.Errorf("preview: a head commit is required")
	}
	repo := normalizeRepo(o.Repo)
	var out []Preview
	seen := map[string]bool{}
	for _, f := range fns {
		src := f.Spec.Source
		if src == nil || src.Git == "" || normalizeRepo(src.Git) != repo {
			continue // an image, an archive or another repository: nothing to build from this PR
		}
		if f.Labels[LabelPreview] != "" {
			continue // already a preview
		}
		if !o.All && !touches(o.Changed, src.Path) {
			continue
		}
		ns := f.Namespace
		if ns == "" {
			return nil, fmt.Errorf("preview: function %s has no namespace", f.Name)
		}
		name := Name(f.Name, o.PR)
		if seen[ns+"/"+name] {
			return nil, fmt.Errorf("preview: %s/%s would preview two functions; shorten their names", ns, name)
		}
		seen[ns+"/"+name] = true
		out = append(out, Preview{
			Of: f.Name, Namespace: ns, Function: copyFor(f, name, o),
			Trigger:    triggerName(f),
			StableURL:  clusterURL(f.Name, ns),
			PreviewURL: clusterURL(name, ns),
		})
	}
	return out, nil
}

func copyFor(f v1alpha1.Function, name string, o Options) v1alpha1.Function {
	var p v1alpha1.Function
	p.APIVersion, p.Kind = v1alpha1.GroupVersion.String(), "Function"
	p.Name, p.Namespace = name, f.Namespace
	// Only Flyerbase's own labels carry over: a GitOps tool's tracking label
	// would make it prune the preview as an unknown resource of its app.
	p.Labels = map[string]string{}
	for k, v := range f.Labels {
		if strings.HasPrefix(k, "flyerbase.dev/") {
			p.Labels[k] = v
		}
	}
	p.Labels[LabelPreview] = fmt.Sprintf("pr-%d", o.PR)
	p.Labels[LabelPreviewOf] = f.Name

	p.Spec = *f.Spec.DeepCopy()
	p.Spec.Source.Revision = o.SHA
	if o.Archive != "" {
		src := p.Spec.Source
		u := strings.NewReplacer("{name}", f.Name, "{dir}", path.Base("/"+strings.Trim(src.Path, "/"))).Replace(o.Archive)
		p.Spec.Source = &v1alpha1.FunctionSource{Archive: u, Env: src.Env}
	}
	p.Spec.Trigger = nil // never delivered production events
	zero, one := int32(0), int32(1)
	p.Spec.Scaling.MinScale, p.Spec.Scaling.MaxScale = &zero, &one
	return p
}

// touches reports whether any changed path is under dir.
func touches(changed []string, dir string) bool {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	return slices.ContainsFunc(changed, func(c string) bool {
		c = strings.Trim(path.Clean("/"+c), "/")
		return dir == "" || c == dir || strings.HasPrefix(c, dir+"/")
	})
}

func normalizeRepo(u string) string {
	u = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(u), "/"), ".git")
	return strings.ToLower(u)
}

// triggerName is the dispatcher trigger the functions controller writes for
// a Function with a trigger.
func triggerName(f v1alpha1.Function) string {
	if f.Spec.Trigger == nil {
		return ""
	}
	return "fn-" + f.Name
}

// clusterURL is Knative's cluster-local address of a Service.
func clusterURL(name, ns string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local", name, ns)
}
