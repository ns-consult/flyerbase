// Where testers and attackers disagree, from desk_status and desk_history
// (docs/problems.md, "The agents page"). Nothing here draws: each function takes the
// desk's answers and says what they come to.
"use strict";

const MINUTE = 60000, AWAKE = 10 * MINUTE, PATIENT = 30 * MINUTE;
const time = (at) => at ? new Date(at).getTime() : 0;

// markOf is what became of a wrong fix: open (it still gets past the tests), unknown
// (nobody could tell, or newer tests were never tried on it), closed (it got past, and
// is caught now) or caught (at once). "" while the checker still has to try it.
function markOf(f) {
  if (f.then === "waits") return "";
  if (f.then === "caught") return "caught";
  return f.then === "passes" && f.now === "caught" ? "closed" : f.then === "passes" && f.now === "passes" ? "open" : "unknown";
}

// shortStory keeps of an item's history what this page shows.
function shortStory(versions) {
  return versions.map((v) => ({ agent: v.agent, locked: !!v.lockedAt,
    attacks: (v.attacks || []).map((a) => ({ agent: a.agent, at: a.at, fakes: (a.fakes || []).map((f) => ({ mark: markOf(f), wrong: f.wrong || "", name: f.name })) })) }));
}

const fakesOf = (story) => story.flatMap((v) => v.attacks.flatMap((a) => a.fakes.map((f) => ({ ...f, agent: a.agent })))).filter((f) => f.mark);

// unanswered is the objections to an item's standing change that a failing test proved
// and that no second agent judged.
function unanswered(t) {
  return (t.attempts || []).filter((a) => a.verified && !a.rejected).flatMap((a) => a.readings || [])
    .filter((r) => r.objects && r.test && r.test.result === "shown" && !r.test.opinion);
}

// familyOf is which maker's model that is: whoever attacks tests runs another than their writer.
function familyOf(model) {
  const m = String(model || "").toLowerCase();
  return /claude|opus|sonnet|haiku|fable/.test(m) ? "claude" : /gemini/.test(m) ? "gemini" : /gpt|codex/.test(m) ? "gpt" : /grok/.test(m) ? "grok" : m;
}

const awake = (a, now) => !!a.doing || now - time(a.seen) < AWAKE;

// waitsForAttack is the items whose tests nobody attacked yet, longest first, each with
// the agents that may do it and whether one of those is awake.
function waitsForAttack(s, now) {
  return (s.cards || []).filter((c) => c.state === "unchecked" && !c.attacks && !c.closes && !(s.agents || []).some((a) => a.doing === "attacking" && a.task === c.task)).map((c) => {
    const t = (s.tasks || []).find((x) => x.task === c.task) || { task: c.task };
    const wrote = (t.writes || []).filter((w) => w.agent === c.agent).slice(-1)[0] || (s.agents || []).find((a) => a.agent === c.agent) || {};
    const may = (s.agents || []).filter((a) => a.seat !== "person" && a.agent !== c.agent && familyOf(a.model) !== familyOf(wrote.model));
    return { t, by: c.agent, for: now - time(c.since), may, ready: may.some((a) => awake(a, now)) };
  }).filter((w) => w.for > 0).sort((a, b) => b.for - a.for);
}

// gapOf is how an item stands between its testers and its attackers, or null where there
// is nothing to say. Lower ranks need a person more.
function gapOf(t, story, waits) {
  const fakes = fakesOf(story || []), n = (mark) => fakes.filter((f) => f.mark === mark).length;
  const open = n("open"), unknown = n("unknown"), closed = n("closed"), proven = unanswered(t), wait = waits.find((w) => w.t.task === t.task);
  if (!fakes.length && !proven.length && !wait) return null;
  const rank = proven.length && !t.released ? 0 : open ? 1 : wait ? 2 : proven.length ? 3 : unknown ? 4 : 5;
  return { t, story: story || [], fakes, open, unknown, closed, caught: n("caught"), proven, wait, rank, look: rank < 5 };
}

// workOf is what each agent did since from, by its id: a kind, when, and on what.
// Attacks are only in the items' histories.
function workOf(s, stories, from, now) {
  const by = new Map();
  const add = (agent, kind, start, end, t) => {
    if (!agent || (end || start) < from) return;
    by.set(agent, [...(by.get(agent) || []), { kind, start: Math.max(from, start), end: Math.max(from, end || start), t }]);
  };
  for (const t of s.tasks || []) {
    for (const w of t.writes || []) add(w.agent, "tests", time(w.started), time(w.ended) || now, t);
    if (t.writing && t.writing.since) add(t.writing.agent, "tests", time(t.writing.since), now, t);
    for (const a of t.attempts || []) {
      add(a.agent, "change", time(a.started), time(a.ended) || now, t);
      for (const r of a.readings || []) add(r.agent, "read", time(r.at), 0, t);
    }
    for (const v of stories.get(t.task) || []) for (const a of v.attacks) add(a.agent, "attack", time(a.at), 0, t);
  }
  for (const list of by.values()) list.sort((a, b) => a.start - b.start);
  return by;
}
