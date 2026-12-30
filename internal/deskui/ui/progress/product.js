// What people can do now that they couldn't before, and how much gets done each day, for
// someone who looks after the product (docs/problems.md, "The progress page"). Reads
// desk_changes. Uses got, problem, items, finished, pcard and small from the page.
"use strict";

let changes = null, changesOf = ""; // desk_changes' answer, and the problem that it is about
const NEWS = 6, DAYS = 7;

// readChanges asks for what the newest release brought as well, where the desk tells that.
async function readChanges() {
  if (!tools.has("desk_changes")) return;
  const asked = problem;
  let r = null;
  try { r = await call("desk_changes", { problem: asked, released: true }); } catch {
    r = await call("desk_changes", { problem: asked }).catch(() => null); // an older desk knows no released
  }
  if (asked === problem && r) { changes = r; changesOf = asked; }
}

function newsRow(c, watch) {
  const title = c.title || c.task, href = watch ? "../demo/?" : "../problems/?";
  return el("div", { class: "news" },
    el("a", { href: href + new URLSearchParams({ problem, task: c.task }) }, el("b", { text: title })),
    c.says ? el("p", { text: c.says }) : null,
    watch ? el("a", { class: "btn", href: href + new URLSearchParams({ problem, task: c.task }), "aria-label": "Watch " + title, text: "▶ Watch" }) : null);
}

// newsCard is what is finished and waits for a release, and what the last one brought.
function newsCard(s) {
  if (!changes || changesOf !== problem) return null;
  const last = changes.last || {}, out = last.changes || (last.tasks || []).map((task) => s.tasks.find((t) => t.task === task) || { task });
  const beta = (changes.changes || []).filter((c) => !changes.branch || c.onBranch);
  if (!beta.length && !out.length) return null;
  const part = (title, list, watch) => list.length ? [el("h3", { text: title }), list.slice(0, NEWS).map((c) => newsRow(c, watch && !!c.demo)),
    list.length > NEWS ? el("details", { "data-keep": "news-" + watch }, el("summary", { text: `${list.length - NEWS} more` }), list.slice(NEWS).map((c) => newsRow(c, watch && !!c.demo))) : null] : [];
  return pcard("What is new", ...part("Finished, and not released yet", beta, true).flat(), ...part(`In the last release, ${when(last.at)}`, out, false).flat());
}

// daysCard is how many items were finished on each of the last days, in the reader's own time.
function daysCard(s) {
  const at = items(s).filter((t) => finished(s, t) && t.doneAt).map((t) => time(t.doneAt));
  const days = Array.from({ length: DAYS }, (_, i) => { const d = new Date(); d.setHours(0, 0, 0, 0); d.setDate(d.getDate() - (DAYS - 1 - i)); return d; });
  const n = days.map((d) => { const next = new Date(d); next.setDate(next.getDate() + 1); return at.filter((t) => t >= +d && t < +next).length; });
  const most = Math.max(...n);
  if (!most) return null;
  return pcard("Finished each day", el("div", { class: "days" }, days.map((d, i) => {
    const bar = el("i", { "aria-hidden": "true" }), name = i === DAYS - 1 ? "Today" : d.toLocaleDateString([], { weekday: "short" });
    bar.style.height = Math.round((90 * n[i]) / most) + "px";
    return el("div", {}, el("b", { text: n[i] }), bar, el("span", { text: name }));
  })));
}

// faultsRow counts the faults that a failing test proved in a finished change and that
// nobody has judged.
function faultsRow(s) {
  const list = items(s).filter((t) => (t.attempts || []).some((a) => a.verified && !a.rejected && proven(a.readings).length));
  return list.length ? el("details", { "data-keep": "faults" }, el("summary", { text: `${sentence(count(list.length, "finished change"))} ${list.length === 1 ? "has" : "have"} a proven fault that nobody judged` }),
    list.map((t) => numRow(el("a", { href: "../problems/?" + new URLSearchParams({ problem, task: t.task }), text: t.title || t.task }), t.released ? "released" : "not released")),
    small("An agent read the change and brought a test that fails on it. The board doesn't know whether it was mended since.")) : null;
}
