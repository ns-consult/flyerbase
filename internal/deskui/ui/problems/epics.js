// The tiles' groups (docs/problems.md, "Epics"): by area, or by the epics that the
// problem's owner groups its items under, if they do.
// Uses ../shared/common.js, and isDone, inParts and areaOf from parts.js.
"use strict";

const hasEpics = (s) => !!s && (s.epics || []).length > 0;
const epicTitle = (s, name) => ((s.epics || []).find((e) => e.name === name) || {}).title || name;

// howFar counts what is done of some tasks. An item that is made in parts counts by
// those, and what is off the board doesn't count.
function howFar(tasks) {
  const real = tasks.filter((t) => t.state !== "closed" && !inParts(t));
  return { done: real.filter(isDone).length, all: real.length };
}

function areaGroups(s) {
  const by = new Map();
  for (const t of s.tasks) {
    const a = areaOf(s, t);
    if (!by.has(a)) by.set(a, []);
    by.get(a).push(t);
  }
  return [...by].map(([area, tasks]) => { const n = howFar(tasks); return { tasks, head: el("h3", { text: `${area} · ${n.done} of ${n.all}` }) }; });
}

// epicGroups has the epics in their owner's order, each with how far it is, and then
// what is in none.
function epicGroups(s) {
  const on = new Set(s.tasks.map((t) => t.task)), known = new Set(s.epics.map((e) => e.name));
  const groups = s.epics.map((e) => {
    const tasks = s.tasks.filter((t) => t.epic === e.name), n = howFar(tasks), later = (e.tasks || []).filter((t) => !on.has(t)).length;
    const fill = el("span", {});
    fill.style.width = (n.all ? (100 * n.done) / n.all : 0) + "%";
    return { tasks, head: el("div", { class: "epichead" }, el("h3", { text: e.title }),
      el("div", { class: "epicbar", role: "img", "aria-label": `${n.done} of ${n.all} done` }, fill), el("span", { class: "epicnum", text: n.all ? `${n.done} of ${n.all} done` : "nothing to do yet" }),
      e.description ? el("p", { class: "muted", text: e.description }) : null,
      later ? el("p", { class: "muted", text: `${later === 1 ? "One more item isn't" : later + " more items aren't"} on the board yet.` }) : null) };
  });
  const rest = s.tasks.filter((t) => !known.has(t.epic));
  if (rest.length) { const n = howFar(rest); groups.push({ tasks: rest, head: el("h3", { text: `In no epic · ${n.done} of ${n.all}` }) }); }
  return groups;
}
