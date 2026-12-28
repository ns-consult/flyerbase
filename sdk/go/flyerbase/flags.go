package flyerbase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// WithConfigURL sets the URL at which flags are asked for (default: the Data
// API's URL, for gateways that serve both).
func WithConfigURL(u string) Option {
	return func(c *Client) { c.config = strings.TrimSuffix(u, "/") }
}

// FlagContext is what the program says of whoever it asks for, such as a plan
// or the device's id as targetingKey. Who somebody is comes from the token,
// whatever it says.
type FlagContext map[string]any

// FlagSet has flags as they were when they were asked for. Its methods can be
// used by several goroutines. Each takes what counts if the flag isn't there,
// is switched off or is of another kind.
type FlagSet struct {
	flags map[string]flag
	err   error // why there are no flags
}

// flag is what the server says of one flag (OFREP).
type flag struct {
	Key          *string         `json:"key"`
	Value        json.RawMessage `json:"value"`
	Variant      string          `json:"variant"`
	Reason       string          `json:"reason"`
	ErrorCode    string          `json:"errorCode"`
	ErrorDetails string          `json:"errorDetails"`
}

// Flags asks for all flags (docs/config.md, "Serving flags"). It sends one
// request. If that fails, there is an error, and the FlagSet beside it can be
// used all the same: it has no flags, so what the program says counts.
func (c *Client) Flags(ctx context.Context, about FlagContext) (*FlagSet, error) {
	return c.flags(ctx, "", about, func(raw json.RawMessage) (map[string]flag, error) {
		var all struct {
			Flags []flag `json:"flags"`
		}
		if err := json.Unmarshal(raw, &all); err != nil {
			return nil, err
		}
		if all.Flags == nil {
			return nil, errors.New("it has no list of flags")
		}
		m := make(map[string]flag, len(all.Flags))
		for _, f := range all.Flags {
			if f.Key != nil {
				m[*f.Key] = f
			}
		}
		return m, nil
	})
}

// Flag asks for one flag, as Flags does for all. One that isn't there is
// ErrNotFound.
func (c *Client) Flag(ctx context.Context, name string, about FlagContext) (*FlagSet, error) {
	// These would lead to another path.
	if name == "" || name == "." || name == ".." {
		return noFlags(fmt.Errorf("flyerbase: %q can't be the name of a flag", name))
	}
	return c.flags(ctx, "/"+url.PathEscape(name), about, func(raw json.RawMessage) (map[string]flag, error) {
		var f flag
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		if f.Key == nil {
			return nil, errors.New("it has no key")
		}
		if *f.Key != name {
			return nil, nil
		}
		return map[string]flag{name: f}, nil
	})
}

func (c *Client) flags(ctx context.Context, path string, about FlagContext, read func(json.RawMessage) (map[string]flag, error)) (*FlagSet, error) {
	if about == nil {
		about = FlagContext{}
	}
	body, err := json.Marshal(map[string]FlagContext{"context": about})
	if err != nil {
		return noFlags(fmt.Errorf("flyerbase: a FlagContext doesn't become JSON: %w", err))
	}
	at := c.once()
	if c.config != "" {
		at.url = c.config
	}
	var raw json.RawMessage
	if err := at.do(ctx, http.MethodPost, "/ofrep/v1/evaluate/flags"+path, json.RawMessage(body), nil, &raw); err != nil {
		return noFlags(err)
	}
	if len(raw) == 0 {
		return noFlags(errors.New("flyerbase: the answer about flags is empty"))
	}
	flags, err := read(raw)
	if err != nil {
		return noFlags(fmt.Errorf("flyerbase: the answer about flags isn't OFREP's: %w", err))
	}
	return &FlagSet{flags: flags}, nil
}

func noFlags(err error) (*FlagSet, error) { return &FlagSet{err: err}, err }

// value is what the server says that the flag gives, or nil.
func (s *FlagSet) value(name string) json.RawMessage {
	f := s.flags[name]
	if f.ErrorCode != "" {
		return nil
	}
	return f.Value
}

// Bool is the flag's value, or or if it has none that is true or false.
func (s *FlagSet) Bool(name string, or bool) bool {
	switch string(s.value(name)) {
	case "true":
		return true
	case "false":
		return false
	}
	return or
}

// String is the flag's value, or or if it has none that is a text.
func (s *FlagSet) String(name, or string) string {
	v := s.value(name)
	if len(v) == 0 || v[0] != '"' {
		return or
	}
	var text string
	if json.Unmarshal(v, &text) != nil {
		return or
	}
	return text
}

// Int is the flag's value, or or if it has none that is a whole number and
// fits an int64. No digit gets lost, however the number is written.
func (s *FlagSet) Int(name string, or int64) int64 {
	if n, ok := wholeNumber(string(s.value(name))); ok {
		return n
	}
	return or
}

// Float is the flag's value, or or if it has none that is a number.
func (s *FlagSet) Float(name string, or float64) float64 {
	v := s.value(name)
	if !isNumber(string(v)) {
		return or
	}
	x, err := strconv.ParseFloat(string(v), 64)
	if err != nil {
		return or
	}
	return x
}

// JSON is the flag's value, or or if it has none that is an object or a list.
// The bytes are the caller's own.
func (s *FlagSet) JSON(name string, or json.RawMessage) json.RawMessage {
	v := s.value(name)
	if len(v) == 0 || v[0] != '{' && v[0] != '[' {
		return or
	}
	return bytes.Clone(v)
}

// Why says for a log how the flag came to its value: the server's variant and
// reason, what is wrong with it, FLAG_NOT_FOUND if it isn't there, or why the
// request failed.
func (s *FlagSet) Why(name string) string {
	if s.err != nil {
		return s.err.Error()
	}
	f, ok := s.flags[name]
	switch {
	case !ok:
		return "FLAG_NOT_FOUND"
	case f.ErrorCode != "" && f.ErrorDetails != "":
		return f.ErrorCode + ": " + f.ErrorDetails
	case f.ErrorCode != "":
		return f.ErrorCode
	case f.Variant != "" && f.Reason != "":
		return f.Variant + ": " + f.Reason
	case f.Variant != "" || f.Reason != "":
		return f.Variant + f.Reason
	}
	return "the server gives no reason"
}

func isNumber(v string) bool { return v != "" && (v[0] == '-' || v[0] >= '0' && v[0] <= '9') }

// wholeNumber reads a JSON number, such as 12, 12.0 or 1.2e1, digit by digit.
func wholeNumber(v string) (int64, bool) {
	if !isNumber(v) {
		return 0, false
	}
	v, negative := strings.CutPrefix(v, "-")
	digits, power, hasPower := strings.Cut(strings.ToLower(v), "e")
	whole, fraction, _ := strings.Cut(digits, ".")
	digits = strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	exp := 0
	if hasPower {
		var err error
		if exp, err = strconv.Atoi(power); err != nil {
			return 0, false
		}
	}
	short := strings.TrimRight(digits, "0")
	// How many zeros come after the digits that are left. An int64 has 19 digits.
	if exp > 19+len(fraction) || exp < -len(digits) {
		return 0, false
	}
	zeros := exp - len(fraction) + len(digits) - len(short)
	if zeros < 0 || len(short)+zeros > 19 {
		return 0, false
	}
	if negative {
		short = "-" + short
	}
	n, err := strconv.ParseInt(short+strings.Repeat("0", zeros), 10, 64)
	return n, err == nil
}
