// What the progress page counts, from desk_status and desk_history. Nothing here
// draws: each function takes the desk's answers and gives numbers.
"use strict";

const HOUR = 3600000;
const time = (at) => at ? new Date(at).getTime() : 0;

// median is the middle of the numbers there are, or null. A few items that lay
// around for days would pull an average far away from what is usual.
function median(list) {
  const l = list.filter((n) => n != null).sort((a, b) => a - b), m = l.length >> 1;
  return !l.length ? null : l.length % 2 ? l[m] : (l[m - 1] + l[m]) / 2;
}

// The stages that an item goes through, last first. Where nothing collects on a
// branch first, what is merged is out.
const stages = [["released", "Released"], ["beta", "Waiting for a release"], ["passed", "Passed its check, not merged yet"], ["checking", "Being checked now"], ["working", "Being worked on"], ["ahead", "Waiting for its tests or an agent"]];
function stageOf(s, t) {
  if (t.released) return "released";
  return { merged: s.branch ? "beta" : "released", verified: "passed", checking: "checking", leased: "working" }[t.state] || "ahead";
}
const finished = (s, t) => ["released", "beta", "passed"].includes(stageOf(s, t));
const outAt = (s, t) => t.released ? time(t.released.at) : stageOf(s, t) === "released" ? time(t.doneAt) : 0;

// An item that is made in parts counts by its parts, and a closed one not at all.
const items = (s) => (s.tasks || []).filter((t) => t.state !== "closed" && t.state !== "in-parts");

// spansOf is how long each step of an item took, in milliseconds, or null for one
// that isn't over. versions are its tests' versions, once they are read.
function spansOf(s, t, versions) {
  const at = (l) => l.filter(Boolean).sort((a, b) => a - b);
  const started = at([...(t.writes || []).map((w) => time(w.started)), ...(versions || []).map((v) => time(v.at))])[0];
  const locked = at((versions || []).map((v) => time(v.lockedAt))).pop();
  const handed = at((t.attempts || []).filter((a) => a.outcome === "done").map((a) => time(a.ended))).pop();
  const done = finished(s, t) ? time(t.doneAt) : 0, out = outAt(s, t);
  const span = (a, b) => a && b && b >= a ? b - a : null;
  return { tests: span(started, locked), code: done ? span(locked, handed) : null, check: done ? span(handed, done) : null, wait: s.branch ? span(done, out) : null, all: span(started, done) };
}

// releasesOf groups the finished items by the release that took them out, oldest
// first, with those that wait for one at the end.
function releasesOf(s) {
  const by = new Map();
  for (const t of items(s).filter((x) => finished(s, x))) {
    const k = t.released ? t.released.at : "";
    by.set(k, [...(by.get(k) || []), t]);
  }
  return [...by].map(([at, tasks]) => ({ at, tasks })).sort((a, b) => (time(a.at) || Infinity) - (time(b.at) || Infinity));
}

// backOf is why a hand-in that had passed was sent back after all, or "".
function backOf(a) {
  const r = a.rejected;
  if (!r) return "";
  if (r.commit) return "Taken back after it was merged";
  if (r.conflictsWith) return "Clashed with another change";
  if ((r.broke || []).length) return "Broke the repository's own checks";
  if (r.takenBack) return "Taken back by whoever made it";
  if (r.opinion) return "A second agent agreed with an objection";
  return "Turned down";
}

const handIns = (s) => items(s).flatMap((t) => (t.attempts || []).filter((a) => a.outcome === "done"));

// wrongFixes counts the deliberately wrong fixes that were tried on tests: how many
// got past the version they were tried on, and how many of those are caught now.
function wrongFixes(histories) {
  const all = histories.flatMap((h) => h.versions || []).flatMap((v) => v.attacks || []).flatMap((a) => a.fakes || []);
  const past = all.filter((f) => f.then === "passes");
  return { tried: all.length, past: past.length, caught: past.filter((f) => f.now === "caught").length };
}
