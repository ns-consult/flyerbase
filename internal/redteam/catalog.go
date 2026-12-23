package redteam

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CatalogURL is OpenRouter's public model list: every major maker's
// models with a release time and price, readable without a key, so the
// daily watch needs no provider account.
const CatalogURL = "https://openrouter.ai/api/v1/models"

// CatalogModel is one entry of the catalog.
type CatalogModel struct {
	ID      string `json:"id"` // maker/model, e.g. anthropic/claude-opus-5.6
	Name    string `json:"name"`
	Created int64  `json:"created"` // Unix seconds
	Pricing struct {
		Prompt     string `json:"prompt"`     // USD per token
		Completion string `json:"completion"` // USD per token
	} `json:"pricing"`
	Architecture struct {
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
}

// Maker is the part of the id before the slash.
func (m CatalogModel) Maker() string {
	maker, _, _ := strings.Cut(m.ID, "/")
	return maker
}

// Price is the model's USD per token.
func (m CatalogModel) Price() Price {
	in, _ := strconv.ParseFloat(m.Pricing.Prompt, 64)
	out, _ := strconv.ParseFloat(m.Pricing.Completion, 64)
	return Price{In: in, Out: out}
}

// Released is the model's release time.
func (m CatalogModel) Released() time.Time { return time.Unix(m.Created, 0).UTC() }

// FetchCatalog reads the catalog.
func FetchCatalog(ctx context.Context, hc *http.Client, url string) ([]CatalogModel, error) {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return nil, fmt.Errorf("catalog: %s: %s", res.Status, b)
	}
	var body struct {
		Data []CatalogModel `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	return body.Data, nil
}

// MajorRule says which releases count as major.
type MajorRule struct {
	// Makers are the catalog's maker prefixes that count.
	Makers []string `json:"makers"`
	// MinOutputPerMillion is the least USD per million output tokens of a
	// frontier tier model. Makers price their top tier far above their
	// fast and small ones, so price separates them without a name list
	// that goes stale with each new naming scheme.
	MinOutputPerMillion float64 `json:"minOutputPerMillion"`
}

// DefaultMajor counts frontier text models from the three labs whose models
// lead the coding and security benchmarks. $12 per million output tokens
// takes in each lab's top tier as listed on 2026-12-23 (Claude Opus, Fable
// and Mythos; GPT astra, pro and cyber; Gemini pro, carbon, argon and neon)
// and leaves out Sonnet, Haiku, sol, luna, flash and lite.
var DefaultMajor = MajorRule{Makers: []string{"anthropic", "google", "openai"}, MinOutputPerMillion: 12}

// Major reports whether the model is a major release under the rule.
func (r MajorRule) Major(m CatalogModel) bool {
	ok := false
	for _, mk := range r.Makers {
		ok = ok || m.Maker() == mk
	}
	if !ok || strings.HasPrefix(m.ID, "~") || strings.Contains(m.ID, ":") || strings.HasSuffix(m.ID, "-latest") {
		return false // aliases and variants (:batch, :free) of a model listed on its own
	}
	if len(m.Architecture.OutputModalities) != 1 || m.Architecture.OutputModalities[0] != "text" {
		return false // image, audio and video models
	}
	return m.Price().Out*1e6 >= r.MinOutputPerMillion
}

// Releases are the major models released at or after since, newest first.
func (r MajorRule) Releases(models []CatalogModel, since time.Time) []CatalogModel {
	var out []CatalogModel
	for _, m := range models {
		if r.Major(m) && !m.Released().Before(since) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created > out[j].Created
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Find returns the catalog entry with the id.
func Find(models []CatalogModel, id string) (CatalogModel, bool) {
	for _, m := range models {
		if m.ID == id {
			return m, true
		}
	}
	return CatalogModel{}, false
}
