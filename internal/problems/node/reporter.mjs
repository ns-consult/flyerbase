// What node --test finds out, a line of JSON for each event that node.go reads. It runs
// in the process that starts the test files, where no code under test does.
import { resolve } from "node:path";

const kinds = new Set(["test:dequeue", "test:start", "test:pass", "test:fail", "test:stdout", "test:stderr"]);

export default async function* report(events) {
  for await (const { type, data: d } of events) {
    if (!kinds.has(type)) continue;
    const e = { type: type.slice("test:".length), file: d.file && resolve(d.file) };
    if (d.message !== undefined) e.text = d.message;
    else {
      e.name = d.name;
      e.nesting = d.nesting;
      e.whole = d.nesting === 0 && resolve(d.name) === e.file; // the file itself
      e.suite = d.details?.type === "suite";
      e.skip = d.skip !== undefined || d.todo !== undefined;
      e.seconds = (d.details?.duration_ms ?? 0) / 1000;
      const err = d.details?.error;
      if (err) {
        e.failure = err.failureType;
        e.error = String(err.cause?.stack ?? err.cause?.message ?? err.cause ?? err.message).slice(0, 8192);
      }
    }
    yield JSON.stringify(e) + "\n";
  }
}
