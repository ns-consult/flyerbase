package preview

import (
	"bytes"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Decode reads the Functions from a multi-document YAML manifest, skipping
// other kinds.
func Decode(raw []byte) ([]v1alpha1.Function, error) {
	var out []v1alpha1.Function
	for _, doc := range splitDocs(raw) {
		var meta struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		}
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			return nil, err
		}
		if meta.Kind != "Function" || !strings.HasPrefix(meta.APIVersion, v1alpha1.GroupName+"/") {
			continue
		}
		var f v1alpha1.Function
		if err := yaml.UnmarshalStrict(doc, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// Encode writes the previews' Functions as one YAML stream for kubectl apply.
func Encode(ps []Preview) ([]byte, error) {
	var b bytes.Buffer
	for i, p := range ps {
		// Marshal only what apply needs: no status or empty metadata fields.
		doc := map[string]any{
			"apiVersion": p.Function.APIVersion, "kind": p.Function.Kind,
			"metadata": map[string]any{"name": p.Function.Name, "namespace": p.Function.Namespace, "labels": p.Function.Labels},
			"spec":     p.Function.Spec,
		}
		y, err := yaml.Marshal(doc)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(y)
	}
	return b.Bytes(), nil
}

// splitDocs splits a YAML stream at "---" lines.
func splitDocs(raw []byte) [][]byte {
	var docs [][]byte
	var cur bytes.Buffer
	flush := func() {
		if len(bytes.TrimSpace(cur.Bytes())) > 0 {
			docs = append(docs, bytes.Clone(cur.Bytes()))
		}
		cur.Reset()
	}
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		if t := bytes.TrimSpace(line); bytes.Equal(t, []byte("---")) || bytes.HasPrefix(t, []byte("--- ")) {
			flush()
			continue
		}
		cur.Write(line)
	}
	flush()
	return docs
}
