// Command components keeps deploy/components.yaml, the list of the programs of
// others that an install runs, true and current:
//
//	go run ./hack/components table     writes the table in docs/versions.md
//	go run ./hack/components support   says what is behind or near the end of its support
//	go run ./hack/components images    prints the images to scan
//
// support and images ask the internet. The weekly check is
// .github/workflows/components.yml.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	listFile  = "deploy/components.yaml"
	envFile   = "deploy/dev/versions.env"
	tableFile = "docs/versions.md"
	begin     = "<!-- begin components: go run ./hack/components table -->\n"
	end       = "<!-- end components -->\n"
	// notice is how long before the end of its support a component is named.
	notice = 45 * 24 * time.Hour
)

type component struct {
	Name       string
	For        string
	Version    string
	Pins       []struct{ Env, File, Text string }
	Range      string
	Kubernetes []string
	Lifecycle  string
	Until      string
	Source     string
	Images     []string
	Manifest   string
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "components:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	cs, err := load(".")
	if err != nil {
		return err
	}
	switch strings.Join(args, " ") {
	case "table":
		return writeTable(".", cs)
	case "support":
		for _, c := range cs {
			ps, err := c.support(ctx, "https://endoflife.date/api/", time.Now())
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			for _, p := range ps {
				_, _ = fmt.Fprintf(out, "- **%s %s** %s ([source](%s))\n", c.Name, c.Version, p, c.Source)
			}
		}
		return nil
	case "images":
		for _, c := range cs {
			images, err := c.images(ctx)
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			for _, i := range images {
				_, _ = fmt.Fprintf(out, "%s\t%s\n", c.Name, i)
			}
		}
		return nil
	}
	return errors.New("usage: components table|support|images")
}

func load(root string) ([]component, error) {
	b, err := os.ReadFile(filepath.Join(root, listFile))
	if err != nil {
		return nil, err
	}
	var list struct{ Components []component }
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("%s: %w", listFile, err)
	}
	return list.Components, nil
}

// unpinned are the places that don't have what the list says of c.
func (c component) unpinned(root string) ([]string, error) {
	var out []string
	for _, p := range c.Pins {
		file, line := p.File, ""
		if p.Env != "" {
			file, line = envFile, p.Env+"="
		}
		b, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return nil, err
		}
		// Whole versions only: 1.2.3 isn't in 1.2.30.
		re := regexp.MustCompile(`(?m)` + map[bool]string{true: "^", false: ""}[line != ""] + regexp.QuoteMeta(line+p.Text) + `([^0-9]|$)`)
		if strings.HasSuffix(p.Text, "@") || strings.HasSuffix(p.Text, "-") {
			re = regexp.MustCompile(regexp.QuoteMeta(line + p.Text))
		}
		if !re.Match(b) {
			out = append(out, fmt.Sprintf("%s doesn't have %s%s", file, line, p.Text))
		}
	}
	return out, nil
}

// cluster is the range of Kubernetes releases that every component supports.
func cluster(cs []component) (from, to string) {
	for _, c := range cs {
		if len(c.Kubernetes) != 2 {
			continue
		}
		if from == "" || minor(c.Kubernetes[0]) > minor(from) {
			from = c.Kubernetes[0]
		}
		if c.Kubernetes[1] != "" && (to == "" || minor(c.Kubernetes[1]) < minor(to)) {
			to = c.Kubernetes[1]
		}
	}
	return from, to
}

func minor(v string) int {
	_, m, _ := strings.Cut(v, ".")
	m, _, _ = strings.Cut(m, ".")
	n, _ := strconv.Atoi(m)
	return n
}

func table(cs []component) string {
	from, to := cluster(cs)
	var b strings.Builder
	b.WriteString("| Component | What for | Version we test | You may run | Kubernetes, by its makers |\n|---|---|---|---|---|\n")
	for _, c := range cs {
		k := "not stated"
		switch {
		case c.Lifecycle == "kubernetes":
			c.Range, k = "**"+from+" to "+to+"**", ""
		case len(c.Kubernetes) == 2 && c.Kubernetes[1] == "":
			k = c.Kubernetes[0] + " or later"
		case len(c.Kubernetes) == 2:
			k = c.Kubernetes[0] + " to " + c.Kubernetes[1]
		}
		fmt.Fprintf(&b, "| [%s](%s) | %s | %s | %s | %s |\n", c.Name, c.Source, c.For, c.Version, c.Range, k)
	}
	return b.String()
}

// withTable is the page with the table in its place.
func withTable(page string, cs []component) (string, error) {
	head, rest, ok := strings.Cut(page, begin)
	_, tail, ok2 := strings.Cut(rest, end)
	if !ok || !ok2 {
		return "", fmt.Errorf("%s has no place for the table", tableFile)
	}
	return head + begin + "\n" + table(cs) + "\n" + end + tail, nil
}

func writeTable(root string, cs []component) error {
	file := filepath.Join(root, tableFile)
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	page, err := withTable(string(b), cs)
	if err != nil {
		return err
	}
	return os.WriteFile(file, []byte(page), 0o644) //nolint:gosec // a page of the docs
}

// support says what is wrong with running c after now: no more support, soon
// none, or a newer patch.
func (c component) support(ctx context.Context, lifecycles string, now time.Time) ([]string, error) {
	if c.Lifecycle == "" {
		if c.Until == "" {
			return nil, nil
		}
		return ending(c.Until, now)
	}
	b, err := get(ctx, lifecycles+c.Lifecycle+".json")
	if err != nil {
		return nil, err
	}
	var cycles []struct {
		Cycle, Latest string
		EOL           any // a date, or whether support has ended
	}
	if err := json.Unmarshal(b, &cycles); err != nil {
		return nil, err
	}
	for _, y := range cycles {
		if c.Version != y.Cycle && !strings.HasPrefix(c.Version, y.Cycle+".") {
			continue
		}
		var out []string
		switch eol := y.EOL.(type) {
		case string:
			if out, err = ending(eol, now); err != nil {
				return nil, err
			}
		case bool:
			if eol {
				out = append(out, "is no longer supported")
			}
		}
		if y.Latest != "" && y.Latest != c.Version {
			out = append(out, "is behind the patch release "+y.Latest)
		}
		return out, nil
	}
	return nil, fmt.Errorf("endoflife.date knows no release of %s that %s is of", c.Lifecycle, c.Version)
}

func ending(date string, now time.Time) ([]string, error) {
	t, err := time.Parse(time.DateOnly, date)
	switch {
	case err != nil:
		return nil, err
	case !now.Before(t):
		return []string{"is no longer supported since " + date}, nil
	case t.Sub(now) < notice:
		return []string{"is supported only until " + date}, nil
	}
	return nil, nil
}

var imageLine = regexp.MustCompile(`(?m)^[\s-]*image:\s*["']?([^\s"']+[:@][^\s"']+)`)

func (c component) images(ctx context.Context) ([]string, error) {
	if c.Manifest == "" {
		return c.Images, nil
	}
	b, err := get(ctx, c.Manifest)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(c.Images)
	for _, m := range imageLine.FindAllStringSubmatch(string(b), -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	if out = slices.Compact(out); len(out) == 0 {
		return nil, fmt.Errorf("%s names no image", c.Manifest)
	}
	return out, nil
}

func get(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 32<<20))
}
