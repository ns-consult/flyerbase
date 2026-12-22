package rollout

import "hash/fnv"

// Pick chooses the revision a cohort key is served by under t. Keys are
// sticky: a key on the candidate stays on it as the weight grows, so one
// document's events, one user's requests or one agent session stay on the
// same revision. Use the document key, subject or session id as the key.
//
// Mirror does not change the answer: mirrored traffic is sent to the
// candidate as a copy, by the router, in addition to this pick.
//
// Pick matches cohorts on the key only; use PickFor when cohorts select on
// other attributes.
func (t Traffic) Pick(rolloutID, key string) string {
	return t.PickFor(rolloutID, key, nil)
}

// Attrs looks up an attribute of the request being routed, for cohorts.
// ok is false when the request does not have it.
type Attrs func(name string) (value string, ok bool)

// PickFor is Pick with the request's attributes: a request in one of the
// split's cohorts goes to the candidate, and the rest are split by weight.
func (t Traffic) PickFor(rolloutID, key string, attrs Attrs) string {
	if t.Weight >= 100 {
		return t.Candidate
	}
	if t.InCohort(key, attrs) {
		return t.Candidate
	}
	if t.Weight <= 0 {
		return t.Stable
	}
	if Bucket(rolloutID, key) < t.Weight*100 {
		return t.Candidate
	}
	return t.Stable
}

// Bucket places a key in 0..9999 for one rollout. Salting by rollout id
// means each rollout's canary cohort is a different set of keys.
func Bucket(rolloutID, key string) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(rolloutID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % 10000)
}

// InCohort reports whether a request is in one of the split's cohorts.
func (t Traffic) InCohort(key string, attrs Attrs) bool {
	for _, c := range t.Cohorts {
		v, ok := key, true
		if c.Attribute != "" {
			if attrs == nil {
				continue
			}
			v, ok = attrs(c.Attribute)
		}
		if ok && c.has(v) {
			return true
		}
	}
	return false
}
