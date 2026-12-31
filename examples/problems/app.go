// Package problems is what a shared problem's board needs of an environment: its rules,
// types and indexes, for a program that makes such environments (flyerbase-boards).
package problems

import (
	"embed"
	"fmt"
	"path"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

//go:embed rules contracts.values.yaml
var files embed.FS

// maxFile keeps a file of rules under what an Environment takes, which has room for 20
// of them, fewer than there are here.
const maxFile = 60_000

// App is the board as an Environment's spec.app.
func App() (*v1alpha1.EnvironmentApp, error) {
	entries, err := files.ReadDir("rules")
	if err != nil {
		return nil, err
	}
	app := &v1alpha1.EnvironmentApp{Rules: map[string]string{}}
	var part strings.Builder
	put := func() {
		if part.Len() > 0 {
			app.Rules[fmt.Sprintf("board-%d.cedar", len(app.Rules))] = part.String()
			part.Reset()
		}
	}
	for _, e := range entries {
		b, err := files.ReadFile(path.Join("rules", e.Name()))
		if err != nil {
			return nil, err
		}
		if path.Ext(e.Name()) != ".cedar" {
			app.Rules[e.Name()] = string(b)
			continue
		}
		if part.Len()+len(b) > maxFile {
			put()
		}
		part.Write(b)
		part.WriteByte('\n')
	}
	put()
	b, err := files.ReadFile("contracts.values.yaml")
	if err != nil {
		return nil, err
	}
	var values struct {
		Data struct {
			Types   map[string]string `json:"types"`
			Indexes string            `json:"indexes"`
		} `json:"data"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		return nil, err
	}
	app.Types, app.Indexes = values.Data.Types, values.Data.Indexes
	return app, nil
}
