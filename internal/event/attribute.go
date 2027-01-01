package event

import (
	"strconv"
	"strings"
)

// Attribute returns a CloudEvents attribute or Flyerbase extension by its
// JSON name (subject, authid, partitionkey, ...), or with a "data." prefix a
// scalar at a dotted path into the JSON data (data.orgId,
// data.value.tenant). Rollout cohorts select events with it. ok is false
// when the attribute is empty or missing, or the path does not end at a
// string, number or boolean.
func (e *Event) Attribute(name string) (string, bool) {
	if path, ok := strings.CutPrefix(name, "data."); ok {
		return e.dataAt(path)
	}
	var v string
	switch name {
	case "id":
		v = e.ID
	case "source":
		v = e.Source
	case "type":
		v = e.Type
	case "subject":
		v = e.Subject
	case "partitionkey":
		v = e.PartitionKey
	case "authtype":
		v = string(e.AuthType)
	case "authid":
		v = e.AuthID
	case "rulesetrevision":
		v = e.RulesetRevision
	case "functionrevision":
		v = e.FunctionRevision
	case "operator":
		v = e.Operator
	case "imported":
		if e.Imported {
			v = "true"
		}
	case "correlationid":
		v = e.CorrelationID
	case "causationid":
		v = e.CausationID
	case "sensitivity":
		v = string(e.Sensitivity)
	case "onbehalfof":
		v = e.OnBehalfOf
	case "agentrevision":
		v = e.AgentRevision
	case "purpose":
		v = e.Purpose
	}
	return v, v != ""
}

func (e *Event) dataAt(path string) (string, bool) {
	if len(e.Data) == 0 || path == "" {
		return "", false
	}
	var cur any
	if err := Unmarshal(e.Data, &cur); err != nil {
		return "", false
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		if cur, ok = m[k]; !ok {
			return "", false
		}
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}
