package flyerbase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strconv"
)

// maxAggregations is how many the API computes in one request.
const maxAggregations = 5

const (
	opCount   = "count"
	opSum     = "sum"
	opAverage = "avg"
)

// Aggregation is a number that Query.Aggregate computes: one made with Count,
// Sum or Average.
type Aggregation struct{ name, op, field string }

// Count counts the documents. Beside a Sum or an Average it counts only those
// that have their fields.
func Count(name string) Aggregation { return Aggregation{name: name, op: opCount} }

// Sum adds up the numbers in field and ignores its other values. It is 0 if
// there are none.
func Sum(name, field string) Aggregation { return Aggregation{name: name, op: opSum, field: field} }

// Average is the mean of the numbers in field, or nil if there are none.
func Average(name, field string) Aggregation {
	return Aggregation{name: name, op: opAverage, field: field}
}

// Aggregates is what Query.Aggregate computed.
type Aggregates struct {
	// Values has each result by the name of its aggregation.
	//
	// A count is an int64. A sum is an int64 if the API gives a whole number,
	// a *big.Int if that is too large for one, and a float64 otherwise. An
	// average is a float64, or nil if there was no number to take it of. A
	// sum or an average can be NaN or infinite.
	Values map[string]any
	// ReadAt is the log sequence that the values are consistent with.
	ReadAt int64
	// Positions are each shard's, as in Page.
	Positions []int64
	// OmittedRules are permit rules the server could not turn into a filter;
	// documents only they allow don't count.
	OmittedRules []string
}

// Aggregate computes up to five numbers over the documents that the query
// matches, in one request and without reading them. Without a Limit every
// document counts; one here may be over 1000.
func (q Query) Aggregate(ctx context.Context, a ...Aggregation) (*Aggregates, error) {
	type aggregation struct {
		Alias string `json:"alias"`
		Op    string `json:"op"`
		Field string `json:"field,omitempty"`
	}
	req := struct {
		queryRequest
		Aggregations []aggregation `json:"aggregations"`
	}{queryRequest: q.req}
	if len(a) == 0 {
		return nil, errors.New("flyerbase: Aggregate needs a Count, a Sum or an Average")
	}
	if len(a) > maxAggregations {
		return nil, fmt.Errorf("flyerbase: %d aggregations, and a request takes %d at most", len(a), maxAggregations)
	}
	names := map[string]bool{}
	for _, x := range a {
		switch {
		case x.op == "":
			return nil, errors.New("flyerbase: an Aggregation is made with Count, Sum or Average")
		case x.name == "":
			return nil, errors.New("flyerbase: an aggregation has an empty name")
		case names[x.name]:
			return nil, fmt.Errorf("flyerbase: two aggregations have the name %q", x.name)
		case x.op != opCount && x.field == "":
			return nil, fmt.Errorf("flyerbase: the aggregation %q has an empty field", x.name)
		}
		names[x.name] = true
		req.Aggregations = append(req.Aggregations, aggregation{Alias: x.name, Op: x.op, Field: x.field})
	}
	var said struct {
		Result       map[string]json.RawMessage `json:"result"`
		ReadAt       int64                      `json:"readAt"`
		Positions    []int64                    `json:"positions"`
		OmittedRules []string                   `json:"omittedRules"`
	}
	if err := q.c.do(ctx, http.MethodPost, "/v1/aggregate", req, nil, &said); err != nil {
		return nil, err
	}
	out := &Aggregates{Values: map[string]any{}, ReadAt: said.ReadAt, Positions: said.Positions, OmittedRules: said.OmittedRules}
	for _, x := range a {
		raw, there := said.Result[x.name]
		if !there {
			return nil, fmt.Errorf("flyerbase: the answer has no value for the aggregation %q", x.name)
		}
		v, ok := x.value(string(bytes.TrimSpace(raw)))
		if !ok {
			return nil, fmt.Errorf("flyerbase: the answer has %.40q for the aggregation %q, which is no %s", raw, x.name, x.op)
		}
		out.Values[x.name] = v
	}
	return out, nil
}

// value is a result as Go has it. ok is false if the text, which is JSON, is
// no result of this aggregation.
func (a Aggregation) value(text string) (v any, ok bool) {
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && a.op != opAverage {
		return n, true
	}
	if a.op == opCount {
		return nil, false
	}
	switch text {
	case "null":
		return nil, a.op == opAverage
	case `"NaN"`:
		return math.NaN(), true
	case `"Infinity"`:
		return math.Inf(1), true
	case `"-Infinity"`:
		return math.Inf(-1), true
	}
	if a.op == opSum {
		if n, whole := new(big.Int).SetString(text, 10); whole {
			return n, true
		}
	}
	// What is too large for a float64 is infinite, as for the API.
	f, err := strconv.ParseFloat(text, 64)
	return f, err == nil || errors.Is(err, strconv.ErrRange)
}
