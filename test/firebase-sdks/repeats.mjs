// When a connection breaks, the SDKs send a write again and run a transaction
// again, without knowing whether the first attempt was saved. Nothing in the
// request ties it to the first one, so Firestore can't tell either: it
// happens the same way there (docs/firestore-api.md). Only replicas.sh breaks
// connections. It writes the time it kills a replica to the file $KILLED, and
// a repeat is an error unless a replica was killed while the test ran.
import { existsSync, readFileSync } from "node:fs";

/** Whether a replica was killed after start (Date.now()). */
export function killedSince(start) {
  const f = process.env.KILLED;
  return !!f && existsSync(f) && Number(readFileSync(f, "utf8")) >= start;
}
