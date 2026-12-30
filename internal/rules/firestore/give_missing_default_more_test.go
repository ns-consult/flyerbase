package firestore_test

import (
	"fmt"
	"testing"
)

// TestGiveMissingDefaultAttackCases covers the weak spots an earlier attack
// found: is null, long key lists, dotted names, lists that are not indexed,
// missing parent maps, and a lone empty-map default.
func TestGiveMissingDefaultAttackCases(t *testing.T) {
	t.Parallel()
	uid := giveMissingDefaultTok("u")
	key := giveMissingDefaultTok("leaf")
	val := giveMissingDefaultTok("v")
	type doc = map[string]any

	body := fmt.Sprintf(`
    match /atk/{id} {
      allow get: if resource.data.get('%[1]s', null) is null;
      allow create: if request.resource.data.get(['a', 'b', 'c', 'd', '%[1]s'], '') == '%[2]s';
      allow update: if request.resource.data.get(['a.b', '%[1]s'], '') == '%[2]s';
      allow delete: if resource.data.get(['items', '0'], 'absent') == 'absent';
      allow list: if request.auth.token.get('%[1]s', null) is null;
    }
    match /atk_pair/{id} {
      allow update: if resource.data.sub.get('%[1]s', null) == request.resource.data.sub.get('%[1]s', null);
    }
    match /atk_map/{id} {
      allow get: if resource.data.get('opts', {}) is map;
    }`, key, val)
	env := giveMissingDefaultImport(t, body, true)

	giveMissingDefaultCheck(t, env, "is null missing", giveMissingDefaultReq{uid: uid, action: "get", path: "atk/1", old: doc{}}, true)
	giveMissingDefaultCheck(t, env, "is null stored null", giveMissingDefaultReq{uid: uid, action: "get", path: "atk/1", old: doc{key: nil}}, true)
	giveMissingDefaultCheck(t, env, "is null present", giveMissingDefaultReq{uid: uid, action: "get", path: "atk/1", old: doc{key: val}}, false)

	five := doc{"a": doc{"b": doc{"c": doc{"d": doc{key: val}}}}}
	giveMissingDefaultCheck(t, env, "five names walk every name", giveMissingDefaultReq{uid: uid, action: "create", path: "atk/1", next: five}, true)
	short := doc{"a": doc{"b": doc{"c": doc{"d": val}}}}
	giveMissingDefaultCheck(t, env, "fourth is not the leaf", giveMissingDefaultReq{uid: uid, action: "create", path: "atk/1", next: short}, false)

	dotted := doc{"a.b": doc{key: val}, "a": doc{"b": doc{key: "other"}}}
	giveMissingDefaultCheck(t, env, "dotted name is one key", giveMissingDefaultReq{uid: uid, action: "update", path: "atk/1", old: doc{}, next: dotted}, true)
	split := doc{"a": doc{"b": doc{key: val}}}
	giveMissingDefaultCheck(t, env, "dotted name is not two keys", giveMissingDefaultReq{uid: uid, action: "update", path: "atk/1", old: doc{}, next: split}, false)

	giveMissingDefaultCheck(t, env, "list is not indexed by 0", giveMissingDefaultReq{uid: uid, action: "delete", path: "atk/1", old: doc{"items": []any{val}}}, true)
	giveMissingDefaultCheck(t, env, "map key 0 is a name", giveMissingDefaultReq{uid: uid, action: "delete", path: "atk/1", old: doc{"items": doc{"0": val}}}, false)

	empty := doc{"sub": doc{}}
	giveMissingDefaultCheck(t, env, "missing left parent denies", giveMissingDefaultReq{uid: uid, action: "update", path: "atk_pair/1", old: doc{}, next: empty}, false)
	giveMissingDefaultCheck(t, env, "missing right parent denies", giveMissingDefaultReq{uid: uid, action: "update", path: "atk_pair/1", old: empty, next: doc{}}, false)
	giveMissingDefaultCheck(t, env, "missing both parents denies", giveMissingDefaultReq{uid: uid, action: "update", path: "atk_pair/1", old: doc{}, next: doc{}}, false)
	giveMissingDefaultCheck(t, env, "present parents missing leaves", giveMissingDefaultReq{uid: uid, action: "update", path: "atk_pair/1", old: empty, next: empty}, true)

	for _, v := range []any{val, []any{val}, nil, int64(1), true} {
		giveMissingDefaultCheck(t, env, "lone empty map on non-map", giveMissingDefaultReq{uid: uid, action: "get", path: "atk_map/1", old: doc{"opts": v}}, false)
	}
	giveMissingDefaultCheck(t, env, "lone empty map when missing", giveMissingDefaultReq{uid: uid, action: "get", path: "atk_map/1", old: doc{}}, true)
	giveMissingDefaultCheck(t, env, "lone empty map when map", giveMissingDefaultReq{uid: uid, action: "get", path: "atk_map/1", old: doc{"opts": doc{}}}, true)
}
