package event

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// FromHTTP reads a CloudEvent delivered over HTTP, in binary mode (ce-*
// headers, data in the body, as the trigger dispatcher sends it) or in
// structured mode (Content-Type application/cloudevents+json).
func FromHTTP(r *http.Request) (*Event, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/cloudevents+json") {
		var e Event
		if err := json.Unmarshal(body, &e); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if e.TransactionSize < 0 {
			return nil, fmt.Errorf("%w: transactionsize %d", ErrInvalid, e.TransactionSize)
		}
		return &e, e.Validate()
	}
	h := func(k string) string { return r.Header.Get("Ce-" + k) }
	e := &Event{
		SpecVersion: h("specversion"), ID: h("id"), Source: h("source"), Type: h("type"),
		Subject: h("subject"), DataContentType: ct, DataSchema: h("dataschema"),
		Sequence: h("sequence"), PartitionKey: h("partitionkey"),
		TraceParent: r.Header.Get("Traceparent"), TraceState: r.Header.Get("Tracestate"),
		AuthType: AuthType(h("authtype")), AuthID: h("authid"), RulesetRevision: h("rulesetrevision"),
		FunctionRevision: h("functionrevision"), Operator: h("operator"), Imported: h("imported") == "true",
		CorrelationID: h("correlationid"), CausationID: h("causationid"),
		Sensitivity: Sensitivity(h("sensitivity")), OnBehalfOf: h("onbehalfof"),
		AgentRevision: h("agentrevision"), ApprovalID: h("approvalid"), Purpose: h("purpose"), Taint: h("taint"),
		TransactionID: h("transactionid"),
	}
	if e.TraceParent == "" {
		e.TraceParent = h("traceparent")
	}
	if s := h("hops"); s != "" {
		if e.Hops, err = strconv.Atoi(s); err != nil {
			return nil, fmt.Errorf("%w: hops %q", ErrInvalid, s)
		}
	}
	if s := h("transactionsize"); s != "" {
		if e.TransactionSize, err = strconv.Atoi(s); err != nil || e.TransactionSize < 1 || s[0] == '+' {
			return nil, fmt.Errorf("%w: transactionsize %q", ErrInvalid, s)
		}
	}
	if s := h("time"); s != "" {
		if e.Time, err = time.Parse(time.RFC3339Nano, s); err != nil {
			return nil, fmt.Errorf("%w: time %q", ErrInvalid, s)
		}
	}
	if len(body) > 0 {
		e.Data = body
	}
	return e, e.Validate()
}

// ToHTTP writes e onto a request in binary mode, the inverse of FromHTTP.
func ToHTTP(e *Event, r *http.Request) {
	set := func(k, v string) {
		if v != "" {
			r.Header.Set("Ce-"+k, v)
		}
	}
	set("specversion", e.SpecVersion)
	set("id", e.ID)
	set("source", e.Source)
	set("type", e.Type)
	set("subject", e.Subject)
	set("time", e.Time.Format(time.RFC3339Nano))
	set("dataschema", e.DataSchema)
	set("sequence", e.Sequence)
	set("partitionkey", e.PartitionKey)
	set("authtype", string(e.AuthType))
	set("authid", e.AuthID)
	set("rulesetrevision", e.RulesetRevision)
	set("functionrevision", e.FunctionRevision)
	set("operator", e.Operator)
	if e.Imported {
		set("imported", "true")
	}
	set("correlationid", e.CorrelationID)
	set("causationid", e.CausationID)
	r.Header.Set("Ce-Hops", strconv.Itoa(e.Hops))
	set("sensitivity", string(e.Sensitivity))
	set("transactionid", e.TransactionID)
	if e.TransactionID != "" && e.TransactionSize != 0 {
		set("transactionsize", strconv.Itoa(e.TransactionSize))
	}
	set("onbehalfof", e.OnBehalfOf)
	set("agentrevision", e.AgentRevision)
	set("approvalid", e.ApprovalID)
	set("purpose", e.Purpose)
	set("taint", e.Taint)
	if e.TraceParent != "" {
		r.Header.Set("Traceparent", e.TraceParent)
	}
	if e.DataContentType != "" {
		r.Header.Set("Content-Type", e.DataContentType)
	}
}
