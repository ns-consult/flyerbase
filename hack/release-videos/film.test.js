// node --test hack/release-videos
"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const { filmOf, partsOf, draw, sideOf } = require("./film.js");
const release = require("./testdata/release.json");

const changed = (demo, more) => ({ last: { commit: "a1", changes: [{ task: "t1", title: "T <1>", says: "It works.", demo, ...more }] } });
const story = { problem: ["An order was paid."], before: [{ line: "<b> 404", mark: "404", look: "Nothing." }], after: [{ line: "$ get it" }, { line: "200", look: "There." }] };

test("a film has the changes with a story, and names the others", () => {
  const f = filmOf(release);
  assert.equal(f.count, 19);
  assert.deepEqual(f.stories.map((x) => x.task), ["keep-wrong-answers-out-of-a-cdn", "see-how-far-one-change-got", "use-files-with-the-emulator"]);
  assert.equal(f.rest.length, 16);
  assert.deepEqual(partsOf(f).map(([name]) => name), ["head", ...f.stories.map((x) => x.task), "rest", "last"]);
  assert.deepEqual(filmOf(changed(story, { demo: { before: {}, after: {} } })).stories, []);
  assert.deepEqual(filmOf({}).stories, []);
});

test("what agents wrote is text, and every line and look is on screen at some time", () => {
  const f = filmOf(changed({ story }));
  const [, takes] = partsOf(f)[1], seen = Array.from({ length: Math.ceil(takes * 10) }, (_, i) => draw(f, "t1", i / 10));
  for (const want of ["T &lt;1&gt;", "An order was paid.", "&lt;b&gt; ", ">404</mark>", "Nothing.", "$ get it</div>", ">200</mark>", "There.", "It works.", "Checked by its locked tests."])
    assert.ok(seen.some((h) => h.includes(want)), want);
  assert.ok(seen.every((h) => !h.includes("<b>") && !h.includes("<1>")));
});

test("it says that somebody read the change only if nobody objects", () => {
  const end = (readings) => { const f = filmOf(changed({ story }, { readings })); return draw(f, "t1", partsOf(f)[1][1] - 0.1); };
  assert.ok(end([{ objects: false }]).includes("no objection"));
  for (const r of [undefined, [], [{ objects: true }], [{}, { objects: true }]]) assert.ok(!end(r).includes("no objection"));
});

test("the longest closing sentence is there as a whole", () => {
  const says = "é".repeat(299) + ".", f = filmOf(changed({ story }, { says }));
  assert.ok(draw(f, "t1", partsOf(f)[1][1] - 0.1).includes(says));
});

test("a side without a look, and one with nothing to show, take their time too", () => {
  assert.ok(sideOf([{ line: "a" }]).takes >= 4);
  const f = filmOf(changed({ story: { problem: ["p"], after: [{ line: "a" }] } }));
  assert.ok(draw(f, "t1", 7).includes("There was no way to do it."));
});
