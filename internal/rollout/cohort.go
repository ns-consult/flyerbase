package rollout

import "hash/fnv"

// Pick chooses the revision a cohort key is served by under t. Keys are
// sticky: a key on the candidate stays on it as the weight grows, so one
// document's events, one user's requests or one agent session stay on the
// same revision. Use the document key, subject or session id as the key.
//
// Mirror does not change the answer: mirrored traffic is sent to the
// candidate as a copy, by the router, in addition to this pick.
func (t Traffic) Pick(rolloutID, key string) string {
	if t.Weight >= 100 {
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
