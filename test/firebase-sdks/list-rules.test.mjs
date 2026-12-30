// Queries of the unchanged web SDK under an imported ruleset: getDocs, a count
// and a listener. The same file passes against Firebase's own emulator with
// list-rules/firestore.rules, so what it expects is what Firestore does.
import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import { initializeApp } from "firebase/app";
import {
  getFirestore, connectFirestoreEmulator, collection, query, where, limit, getDocs, getCountFromServer,
  onSnapshot, setLogLevel, terminate,
} from "firebase/firestore";
import { initializeApp as adminApp } from "firebase-admin/app";
import { getFirestore as adminFirestore } from "firebase-admin/firestore";

process.env.FIRESTORE_EMULATOR_HOST ??= "127.0.0.1:8095";
const [host, port] = process.env.FIRESTORE_EMULATOR_HOST.split(":");
const projectId = process.env.PROJECT ?? "demo";
setLogLevel("silent"); // the refusals
const server = adminFirestore(adminApp({ projectId }));
const clients = {};
for (const [uid, claims] of Object.entries({
  ann: { tenant: "t1", teams: ["t1", "t3"] },
  bob: { tenant: "t2", teams: [] },
  cat: {},
  dan: { tenant: null, teams: "t1" },
})) {
  clients[uid] = getFirestore(initializeApp({ projectId, apiKey: "x" }, uid));
  connectFirestoreEmulator(clients[uid], host, Number(port), { mockUserToken: { sub: uid, user_id: uid, ...claims } });
}

before(async () => {
  const b = server.batch();
  b.set(server.doc("users/ann"), { admin: true, tenant: "t1" });
  b.set(server.doc("users/bob"), { admin: false, tenant: "t2" });
  b.set(server.doc("orgs/o1/members/ann"), {});
  b.set(server.doc("blocked/bob"), {});
  for (const c of ["tenants", "teams", "orgs/o1/notes", "tasks", "mine", "open", "all", "pages"]) {
    b.set(server.doc(`${c}/1`), { tenant: "t1", owner: "ann" });
    b.set(server.doc(`${c}/2`), { tenant: "t2", owner: "bob" });
    b.set(server.doc(`${c}/3`), { tenant: "t3", owner: "bob" });
  }
  await b.commit();
});
after(async () => {
  await Promise.all([...Object.values(clients).map((c) => terminate(c)), server.terminate()]);
});

const tenant = (t) => where("tenant", "==", t);
const own = (uid) => where("owner", "==", uid);
// What a query finds: ids, null for a refusal, or "" for either a refusal, as
// from Firestore, or no documents. Flyerbase adds what the rules allow to the
// query instead of comparing the two, so it can find that nothing is both.
for (const [name, uid, path, constraints, want] of [
  ["a claim against a field", "ann", "tenants", [tenant("t1")], "1"],
  ["without the claim", "cat", "tenants", [tenant("t1")], null],
  ["with null for the claim", "dan", "tenants", [tenant("t1")], ""],
  ["a field in a list claim", "ann", "teams", [where("tenant", "in", ["t1", "t3"])], "1,3"],
  ["an empty list claim", "bob", "teams", [tenant("t1")], null],
  ["a claim that is no list", "dan", "teams", [tenant("t2")], null],
  ["a member of the collection's parent", "ann", "orgs/o1/notes", [], "1,2,3"],
  ["not a member", "bob", "orgs/o1/notes", [], null],
  ["|| with a look-up that says yes", "ann", "tasks", [], "1,2,3"],
  ["|| with a look-up that says no", "bob", "tasks", [own("bob")], "2,3"],
  ["a field against a looked up one", "bob", "mine", [tenant("t2")], "2"],
  ["nobody to look up", "cat", "mine", [tenant("t2")], null],
  ["not blocked", "ann", "open", [], "1,2,3"],
  ["blocked", "bob", "open", [], null],
  ["no limit", "ann", "all", [], "1,2,3"],
  ["no limit wanted, one given", "ann", "all", [limit(5)], null],
  ["a limit over a page of ours", "ann", "pages", [limit(1200)], "1,2,3"],
  ["a limit over the rule's", "ann", "pages", [limit(1501)], null],
  ["a limit wanted, none given", "ann", "pages", [], null],
]) {
  test(name, async () => {
    const q = query(collection(clients[uid], path), ...constraints);
    const ids = (s) => s.docs.map((d) => d.id).sort().join();
    const asked = {
      getDocs: () => getDocs(q).then(ids),
      // A listener has no more than 1000 documents here.
      ...(path !== "pages" && {
        onSnapshot: () => new Promise((yes, no) => {
          const stop = onSnapshot(q, { includeMetadataChanges: true }, (s) => { if (!s.metadata.fromCache) { stop(); yes(ids(s)); } }, no);
        }),
      }),
      getCountFromServer: () => getCountFromServer(q).then((s) => s.data().count),
    };
    for (const [how, ask] of Object.entries(asked)) {
      if (want === "") {
        const got = await ask().catch((e) => e.code);
        assert.ok(["permission-denied", "", 0].includes(got), `${how}: ${got}`);
      } else if (want === null) {
        await assert.rejects(ask, { code: "permission-denied" }, how);
      } else {
        assert.equal(await ask(), how === "getCountFromServer" ? want.split(",").length : want, how);
      }
    }
  });
}
