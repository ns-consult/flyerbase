package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// CheckFinding is one mistake or unknown outcome found by Check.
// Flag is empty for findings about the file itself.
type CheckFinding struct {
	Flag   string `json:"flag,omitempty"`
	Text   string `json:"text"`
	isFile bool
}

// CheckReport is the result of checking a flag set file locally.
type CheckReport struct {
	Flags    int            `json:"flags"`
	Mistakes []CheckFinding `json:"mistakes"`
	CantTell []CheckFinding `json:"cantTell"`
}

// Check validates a flag set JSON document without talking to any server.
// It returns an error only if raw is not a single JSON object; mistakes in
// the flag set itself are returned in the report.
func Check(raw []byte) (*CheckReport, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: flag set must be a JSON object", ErrInvalid)
	}
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing content after JSON object", ErrInvalid)
	}
	if top == nil {
		return nil, fmt.Errorf("%w: flag set must be a JSON object", ErrInvalid)
	}

	rep := &CheckReport{
		Mistakes: []CheckFinding{},
		CantTell: []CheckFinding{},
	}
	addFileMistake := func(text string) {
		rep.Mistakes = append(rep.Mistakes, CheckFinding{Text: text, isFile: true})
	}

	evaluators := map[string]any{}
	var rawFlags map[string]json.RawMessage
	hasFlagsObj := false

	for _, k := range slices.Sorted(maps.Keys(top)) {
		v := top[k]
		switch k {
		case "$schema":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				addFileMistake("field $schema must be a string")
			}
		case "metadata":
			var m map[string]any
			if err := json.Unmarshal(v, &m); err != nil {
				addFileMistake("field metadata must be an object")
			}
		case "$evaluators":
			var rawEval map[string]json.RawMessage
			if err := json.Unmarshal(v, &rawEval); err != nil {
				addFileMistake("field $evaluators must be an object")
			} else {
				for ek, ev := range rawEval {
					var parsed any
					if json.Unmarshal(ev, &parsed) == nil {
						evaluators[ek] = parsed
					}
				}
			}
		case "flags":
			if err := json.Unmarshal(v, &rawFlags); err != nil {
				addFileMistake("field flags must be an object")
			} else if len(rawFlags) == 0 {
				addFileMistake("no flags")
			} else {
				hasFlagsObj = true
			}
		default:
			addFileMistake(fmt.Sprintf("unknown field %s", strconv.Quote(k)))
		}
	}
	if _, ok := top["flags"]; !ok {
		addFileMistake("no flags")
	}
	if !hasFlagsObj {
		return rep, nil
	}

	rep.Flags = len(rawFlags)
	analyzer := &targetingAnalyzer{
		evaluators: evaluators,
		cache:      map[string]ruleSummary{},
	}

	for _, name := range slices.Sorted(maps.Keys(rawFlags)) {
		checkFlag(name, rawFlags[name], analyzer, rep)
	}
	return rep, nil
}

func checkFlag(name string, raw json.RawMessage, analyzer *targetingAnalyzer, rep *CheckReport) {
	addMistake := func(text string) {
		rep.Mistakes = append(rep.Mistakes, CheckFinding{Flag: name, Text: text})
	}
	if !flagPattern.MatchString(name) {
		addMistake("invalid flag name")
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && !bytes.Equal(trimmed, []byte("null"))) {
		addMistake("flag must be an object")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		addMistake("flag must be an object")
		return
	}

	for _, k := range slices.Sorted(maps.Keys(fields)) {
		switch k {
		case "state", "variants", "defaultVariant", "targeting", "metadata":
		default:
			addMistake(fmt.Sprintf("unknown field %s", strconv.Quote(k)))
		}
	}

	if rawState, ok := fields["state"]; !ok {
		addMistake("state must be ENABLED or DISABLED")
	} else {
		var state string
		if err := json.Unmarshal(rawState, &state); err != nil || (state != "ENABLED" && state != "DISABLED") {
			addMistake("state must be ENABLED or DISABLED")
		}
	}

	if rawMeta, ok := fields["metadata"]; ok {
		var meta map[string]any
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			addMistake("field metadata must be an object")
		}
	}

	var variants map[string]json.RawMessage
	hasVariants := false
	if rawVariants, ok := fields["variants"]; !ok {
		addMistake("no variants")
	} else if err := json.Unmarshal(rawVariants, &variants); err != nil {
		addMistake("variants must be an object")
	} else if len(variants) == 0 {
		addMistake("no variants")
	} else {
		hasVariants = true
	}

	if !hasVariants {
		return
	}

	if rawDefault, ok := fields["defaultVariant"]; ok {
		var dv string
		if err := json.Unmarshal(rawDefault, &dv); err != nil {
			addMistake("field defaultVariant must be a string")
		} else if dv != "" {
			if _, exists := variants[dv]; !exists {
				addMistake(fmt.Sprintf("defaultVariant %s is not one of the variants", strconv.Quote(dv)))
			}
		}
	}

	rawTargeting, ok := fields["targeting"]
	if !ok {
		return
	}
	var targeting any
	if err := json.Unmarshal(rawTargeting, &targeting); err != nil {
		return
	}

	res := analyzer.analyzeFlag(targeting)
	sortedVariants := slices.Sorted(maps.Keys(variants))
	quotedVariants := make([]string, len(sortedVariants))
	for i, v := range sortedVariants {
		quotedVariants[i] = strconv.Quote(v)
	}
	variantList := strings.Join(quotedVariants, ", ")

	for _, outcome := range slices.Sorted(maps.Keys(res.outcomes)) {
		if _, exists := variants[outcome]; !exists {
			addMistake(fmt.Sprintf("targeting outcome %s is not a variant (variants: %s)", strconv.Quote(outcome), variantList))
		}
	}
	for _, ref := range slices.Sorted(maps.Keys(res.missing)) {
		addMistake(fmt.Sprintf("unknown shared rule %s", strconv.Quote(ref)))
	}
	for _, ref := range slices.Sorted(maps.Keys(res.cycles)) {
		addMistake(fmt.Sprintf("shared rule %s refers to itself", strconv.Quote(ref)))
	}
	if res.unsure {
		rep.CantTell = append(rep.CantTell, CheckFinding{
			Flag: name,
			Text: "targeting uses an expression whose outcome this command can't tell",
		})
	}
}

type ruleSummary struct {
	outcomes map[string]struct{}
	missing  map[string]struct{}
	cycles   map[string]struct{}
	unsure   bool
}

func newRuleSummary() ruleSummary {
	return ruleSummary{
		outcomes: map[string]struct{}{},
		missing:  map[string]struct{}{},
		cycles:   map[string]struct{}{},
	}
}

func (s *ruleSummary) merge(other ruleSummary, inOutcome bool) {
	for k := range other.missing {
		s.missing[k] = struct{}{}
	}
	for k := range other.cycles {
		s.cycles[k] = struct{}{}
	}
	if inOutcome {
		for k := range other.outcomes {
			s.outcomes[k] = struct{}{}
		}
		if other.unsure {
			s.unsure = true
		}
	}
}

type targetingAnalyzer struct {
	evaluators map[string]any
	cache      map[string]ruleSummary
}

func (a *targetingAnalyzer) analyzeFlag(targeting any) ruleSummary {
	res := newRuleSummary()
	stack := map[string]bool{}
	a.walk(targeting, true, stack, &res)
	return res
}

// walk traverses node, accumulating outcomes/unsure when inOutcome is true,
// and missing/cyclic $ref names in all positions. It reports whether any
// active-stack cycle back-edge was encountered during the walk.
func (a *targetingAnalyzer) walk(node any, inOutcome bool, stack map[string]bool, res *ruleSummary) bool {
	switch v := node.(type) {
	case nil:
		return false
	case string:
		if inOutcome {
			res.outcomes[v] = struct{}{}
		}
		return false
	case bool:
		if inOutcome {
			res.outcomes[strconv.FormatBool(v)] = struct{}{}
		}
		return false
	case []any:
		hitCycle := false
		for _, elem := range v {
			if a.walk(elem, false, stack, res) {
				hitCycle = true
			}
		}
		return hitCycle
	case map[string]any:
		if len(v) == 0 {
			return false
		}
		if len(v) > 1 {
			hitCycle := false
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if a.walk(v[k], false, stack, res) {
					hitCycle = true
				}
			}
			return hitCycle
		}
		var op string
		var arg any
		for k, val := range v {
			op, arg = k, val
		}
		switch op {
		case "if":
			args, ok := arg.([]any)
			if !ok {
				if inOutcome {
					res.unsure = true
				}
				return a.walk(arg, false, stack, res)
			}
			hitCycle := false
			for i := 0; i < len(args); {
				if i == len(args)-1 {
					if a.walk(args[i], inOutcome, stack, res) {
						hitCycle = true
					}
					break
				}
				if a.walk(args[i], false, stack, res) {
					hitCycle = true
				}
				if a.walk(args[i+1], inOutcome, stack, res) {
					hitCycle = true
				}
				i += 2
			}
			return hitCycle
		case "fractional":
			args, ok := arg.([]any)
			if !ok {
				if inOutcome {
					res.unsure = true
				}
				return a.walk(arg, false, stack, res)
			}
			hitCycle := false
			start := 0
			if len(args) > 0 {
				if _, isList := args[0].([]any); !isList {
					if a.walk(args[0], false, stack, res) {
						hitCycle = true
					}
					start = 1
				}
			}
			for i := start; i < len(args); i++ {
				share, ok := args[i].([]any)
				if !ok {
					if a.walk(args[i], false, stack, res) {
						hitCycle = true
					}
					continue
				}
				if len(share) > 0 {
					if a.walk(share[0], inOutcome, stack, res) {
						hitCycle = true
					}
					for j := 1; j < len(share); j++ {
						if a.walk(share[j], false, stack, res) {
							hitCycle = true
						}
					}
				}
			}
			return hitCycle
		case "$ref":
			refName, ok := arg.(string)
			if !ok {
				if inOutcome {
					res.unsure = true
				}
				return a.walk(arg, false, stack, res)
			}
			return a.walkRef(refName, inOutcome, stack, res)
		default:
			if inOutcome {
				res.unsure = true
			}
			return a.walk(arg, false, stack, res)
		}
	default:
		return false
	}
}

func (a *targetingAnalyzer) walkRef(refName string, inOutcome bool, stack map[string]bool, res *ruleSummary) bool {
	body, exists := a.evaluators[refName]
	if !exists {
		res.missing[refName] = struct{}{}
		return false
	}
	if stack[refName] {
		res.cycles[refName] = struct{}{}
		return true
	}
	if cached, ok := a.cache[refName]; ok {
		res.merge(cached, inOutcome)
		return false
	}
	stack[refName] = true
	sub := newRuleSummary()
	hitCycle := a.walk(body, true, stack, &sub)
	delete(stack, refName)
	if !hitCycle {
		a.cache[refName] = sub
	}
	res.merge(sub, inOutcome)
	return hitCycle
}

// WriteText writes the human-readable report to w.
func (r *CheckReport) WriteText(w io.Writer) error {
	all := make([]CheckFinding, 0, len(r.Mistakes)+len(r.CantTell))
	all = append(all, r.Mistakes...)
	all = append(all, r.CantTell...)
	slices.SortStableFunc(all, func(a, b CheckFinding) int {
		if a.isFile != b.isFile {
			if a.isFile {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Flag, b.Flag)
	})
	for _, f := range all {
		var prefix string
		switch {
		case f.isFile:
			prefix = "the file"
		case !flagPattern.MatchString(f.Flag):
			prefix = strconv.Quote(f.Flag)
		default:
			prefix = f.Flag
		}
		if _, err := fmt.Fprintf(w, "%s: %s\n", prefix, f.Text); err != nil {
			return err
		}
	}
	if len(r.Mistakes) == 0 {
		if r.Flags == 1 {
			_, err := io.WriteString(w, "1 flag is fine\n")
			return err
		}
		_, err := fmt.Fprintf(w, "%d flags are fine\n", r.Flags)
		return err
	}
	return nil
}

// WriteJSON writes the report as one JSON object to w, escaping all control
// characters so nothing unprintable reaches a terminal.
func (r *CheckReport) WriteJSON(w io.Writer) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return err
	}
	_, err := w.Write(escapeJSONControls(buf.Bytes()))
	return err
}

func escapeJSONControls(b []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(b))
	for _, r := range string(b) {
		if unicode.IsControl(r) && r != '\n' {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.Bytes()
}
