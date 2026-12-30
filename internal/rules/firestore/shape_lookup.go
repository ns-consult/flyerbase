package firestore

import (
	"github.com/ns-consult/flyerbase/internal/rules"
)

func init() {
	rules.LoadImported = loadImportedShaper
}

func loadImportedShaper(dir string) (func(typ string, attrs map[string]any) map[string]any, error) {
	m, err := LoadManifest(dir)
	if err != nil {
		return nil, err
	}
	byName := map[string]*TypeInfo{}
	for i := range m.Types {
		byName[m.Types[i].Name] = &m.Types[i]
	}
	return func(typ string, attrs map[string]any) map[string]any {
		ti, ok := byName[typ]
		if !ok || attrs == nil {
			return attrs
		}
		return shapeDoc(attrs, nil, ti)
	}, nil
}

// ShapeLookup is the document that get() finds, shaped as the rules expect.
func (m *Manifest) ShapeLookup(typ string, attrs map[string]any) map[string]any {
	if m == nil || attrs == nil {
		return attrs
	}
	for i := range m.Types {
		if m.Types[i].Name == typ {
			return shapeDoc(attrs, nil, &m.Types[i])
		}
	}
	return attrs
}
