// Package cors lets pages at other addresses call a service from a browser.
package cors

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Usage describes the services' -cors-origins flag.
const Usage = "comma-separated addresses (scheme://host[:port]) of the pages that may call this service from a browser, such as https://app.example.com; empty allows none"

// Rule says who may call a service from a browser, and how.
type Rule struct {
	// Origins are the pages' addresses, as Parse returns them.
	Origins []string
	// Methods and Headers are those that the service takes.
	Methods, Headers []string
	// Expose are response headers a browser may read, in addition to ETag and Retry-After.
	Expose []string
}

// Parse reads a comma-separated list of origins. The error for one that no
// browser would send names it.
func Parse(list string) ([]string, error) {
	var origins []string
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if err := check(entry); err != nil {
			return nil, fmt.Errorf("-cors-origins: %q %w", entry, err)
		}
		origins = append(origins, entry)
	}
	return origins, nil
}

// check tells whether a browser can send origin in an Origin header, which has
// the scheme and the host in small letters and leaves out the usual port.
func check(origin string) error {
	bad := errors.New("isn't an address such as https://app.example.com or http://localhost:5173")
	scheme, rest, ok := strings.Cut(origin, "://")
	if !ok || !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
		return bad
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host != rest {
		return bad // there is a path, a query, a fragment or a user
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if strings.HasPrefix(rest, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" {
			return bad
		}
		host = "[" + ip.String() + "]"
	} else if !isName(host) {
		return bad
	}
	want := strings.ToLower(scheme) + "://" + host
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return bad
		}
		if usual := map[string]uint64{"http": 80, "https": 443}[u.Scheme]; n != usual {
			want += ":" + strconv.FormatUint(n, 10)
		}
	} else if strings.HasSuffix(rest, ":") {
		return bad
	}
	if origin != want {
		return fmt.Errorf("never matches, since browsers send it as %s", want)
	}
	return nil
}

func isName(host string) bool {
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if label == "" || strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			return false
		}
	}
	return true
}

// Handler answers the question that a browser asks before a request (the
// preflight) and adds to all other answers of next what a browser needs to
// show them to a page at one of the origins. Cookies are never allowed: every
// request carries its token. Without origins it is next itself.
func (c Rule) Handler(next http.Handler) http.Handler {
	if len(c.Origins) == 0 {
		return next
	}
	methods, headers := strings.Join(c.Methods, ", "), strings.Join(c.Headers, ", ")
	exposeList := make([]string, 0, 2+len(c.Expose))
	exposeList = append(exposeList, "ETag", "Retry-After")
	exposeList = append(exposeList, c.Expose...)
	expose := strings.Join(exposeList, ", ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Vary", "Origin")
		sent := r.Header.Values("Origin")
		allowed := len(sent) == 1 && slices.Contains(c.Origins, sent[0])
		if allowed {
			h.Set("Access-Control-Allow-Origin", sent[0])
			h.Set("Access-Control-Expose-Headers", expose)
		}
		if r.Method != http.MethodOptions || len(sent) == 0 || r.Header.Get("Access-Control-Request-Method") == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !allowed {
			http.Error(w, "this page's address is not in -cors-origins", http.StatusForbidden)
			return
		}
		h.Set("Access-Control-Allow-Methods", methods)
		h.Set("Access-Control-Allow-Headers", headers)
		h.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
	})
}
