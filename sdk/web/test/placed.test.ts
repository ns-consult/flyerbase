// Where a list's changes go: applied one by one, whatever they are, they
// turn the list before into the list after.
import { test } from "node:test";
import assert from "node:assert/strict";
import { placed, type ChangeType } from "../src/index.js";

test("changes applied by their places give the new list", () => {
  let seed = 7;
  const random = (n: number) => (seed = (seed * 48271) % 2147483647) % n;
  for (let round = 0; round < 500; round++) {
    const before = "abcdefg".slice(0, random(8)).split("").filter(Boolean);
    const after = before.filter(() => random(4) > 0);
    const moved = new Set<string>();
    for (const id of after.slice()) {
      if (random(3) > 0) continue;
      moved.add(id);
      after.splice(after.indexOf(id), 1);
      after.splice(random(after.length + 1), 0, id);
    }
    for (const id of "xyz".slice(0, random(4))) after.splice(random(after.length + 1), 0, id);
    const change = (type: ChangeType, path: string) => ({ type, doc: { path } });
    const changes = [
      ...before.filter((p) => !after.includes(p)).map((p) => change("removed", p)),
      ...after.filter((p) => !before.includes(p) || moved.has(p)).map((p) => change(before.includes(p) ? "modified" : "added", p)),
    ];
    const docs = (l: string[]) => l.map((path) => ({ path }));
    const list = before.slice();
    for (const c of placed(changes, docs(before), docs(after))) {
      assert.equal(c.oldIndex < 0, c.type === "added");
      assert.equal(c.newIndex < 0, c.type === "removed");
      if (c.oldIndex >= 0) assert.equal(list.splice(c.oldIndex, 1)[0], c.doc.path);
      if (c.newIndex >= 0) list.splice(c.newIndex, 0, c.doc.path);
    }
    assert.deepEqual(list, after, `${before.join("")} to ${after.join("")}`);
  }
});
