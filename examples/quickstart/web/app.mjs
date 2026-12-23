// The Flyerbase web SDK against flyerbase-emulator (docs/quickstart.md). It
// runs in Node here so the quickstart needs no bundler; in a browser the
// same code goes in your app.
import { Flyerbase } from "@flyerbase/web";

// The emulator trusts a token's claims without a signature, as Firebase's
// emulators do. A real deployment takes tokens from the Auth API.
const token = (uid) => Buffer.from(JSON.stringify({ sub: uid })).toString("base64url");
const db = new Flyerbase({ url: "http://127.0.0.1:8090", token: () => token("alice") });

const notes = db.collection("notes");
const ref = notes.doc(`n${Date.now()}`);
const { version } = await ref.create({ owner: "alice", text: "Buy milk" });
console.log("read back:", (await ref.get({ minVersion: version })).data());

const page = await notes.where("owner", "==", "alice").get();
console.log(`alice has ${page.docs.length} notes`);

// A listener on alice's notes sees the next write.
await new Promise((resolve, reject) => {
  let first = true;
  const stop = notes.where("owner", "==", "alice").limit(50).onSnapshot((s) => {
    if (first) {
      first = false;
      ref.update({ text: "Buy oat milk" });
      return;
    }
    console.log("listener saw:", s.docs.find((d) => d.path === ref.path)?.data().text);
    stop();
    resolve();
  }, reject);
});
