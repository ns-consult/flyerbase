// A Firebase app, unchanged except for the emulator line: it uses the
// Firebase JS SDK's own API against flyerbase-emulator's Firestore-compatible
// endpoint (docs/quickstart.md). Start the emulator with -firestore first.
import { initializeApp } from "firebase/app";
import {
  getFirestore, connectFirestoreEmulator, doc, setDoc, getDoc, updateDoc,
  collection, query, where, getDocs, onSnapshot,
} from "firebase/firestore";

const app = initializeApp({ projectId: "demo" });
const db = getFirestore(app);
// The same call you make for Firebase's own emulator. mockUserToken signs
// you in as alice; the emulator trusts it without a signature.
connectFirestoreEmulator(db, "127.0.0.1", 8091, { mockUserToken: { sub: "alice", user_id: "alice" } });

const ref = doc(db, "notes", `n${Date.now()}`);
await setDoc(ref, { owner: "alice", text: "Buy milk" });
console.log("read back:", (await getDoc(ref)).data());

const mine = await getDocs(query(collection(db, "notes"), where("owner", "==", "alice")));
console.log(`alice has ${mine.size} notes`);

// A listener sees the next change.
await new Promise((resolve) => {
  let first = true;
  const stop = onSnapshot(ref, (s) => {
    if (first) {
      first = false;
      updateDoc(ref, { text: "Buy oat milk" });
      return;
    }
    console.log("listener saw:", s.data().text);
    stop();
    resolve();
  });
});
process.exit(0);
