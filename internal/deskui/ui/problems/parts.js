// An item that is too big for one change, made in parts (docs/problems.md, "The
// problem page"): the parts that an agent names, a person's yes to them, and the
// parts as tasks of their own. The item itself is done once all of them are.
// Uses ../shared/common.js, and status, picked, reload, render, who, waitsToGoOut
// and begin from problem.js, and draftOf from agents.js.
"use strict";

const inParts = (t) => (t.parts || []).length > 0;
// realTasks leaves out the items that are made in parts: their parts are the
// work, so that nothing counts twice.
const realTasks = (s) => s.tasks.filter((t) => !inParts(t));
const partsOf = (s, t) => (t.parts || []).map((id) => s.tasks.find((x) => x.task === id)).filter(Boolean);
const isDone = (t) => t.state === "merged" || t.state === "verified";
// waitsForPart says that nobody can do anything about a part yet: others have to
// be done first.
const waitsForPart = (t) => t.state === "waiting-for-lock" && (t.waitsFor || []).length > 0;
const partsDone = (s, t) => { const l = partsOf(s, t).filter((x) => x.state !== "closed"); return `${l.filter(isDone).length} of ${l.length} parts done`; };

// areaOf is where the map draws a task. A part gets an area only with its tests,
// and the item that it came from has none, so they go by each other's.
function areaOf(s, t) {
  let top = t;
  for (let i = 0; i < 20 && top.partOf; i++) top = s.tasks.find((x) => x.task === top.partOf) || { task: "" };
  const kin = (x, deep) => x.area || (deep ? partsOf(s, x).map((p) => kin(p, deep - 1)).find(Boolean) : "");
  return t.area || kin(top, 20) || "Other";
}

// isKin says whether two tasks belong to the same item: one is the other's part,
// or both are parts of it.
const isKin = (a, b) => a.task !== b.task && (a.partOf === b.task || b.partOf === a.task || !!a.partOf && a.partOf === b.partOf);

const openTask = (id, text) => el("button", { type: "button", class: "link", text, onclick: () => { picked = id; render(); } });
const nameOf = (s, id) => { const t = s.tasks.find((x) => x.task === id); return t ? t.title || t.task : id; };
// numbers writes 1, 1 and 2, or 1, 2 and 3.
const numbers = (l) => l.length < 2 ? String(l[0]) : l.slice(0, -1).join(", ") + " and " + l[l.length - 1];

// askedParts is the task whose parts question n is about, while the yes is open.
function askedParts(s, n) { return s.tasks.find((t) => t.split && t.split.question === n.id && !t.split.agreed && !t.split.refused && !inParts(t)); }

// judgeOf is the agent that judges the parts which another one would make of t.
const judgeOf = (s, t) => agentsNow(s).find((a) => a.doing === "judging-split" && a.task === t.task);

const partList = (parts) => el("ol", { class: "parts" }, parts.map((x) => el("li", {}, el("b", { text: x.title }), (x.after || []).length ? el("span", { class: "muted", text: ` after ${numbers(x.after)}` }) : null, el("div", { class: "words", text: x.wants || "" }))));

// refusedBox shows the parts that an agent said no to, and why. It stays until
// somebody names others or writes the item's tests.
function refusedBox(t) {
  const no = t.split && t.split.refused;
  return no ? el("div", { class: "banner info" }, el("div", {}, el("b", { text: "It isn't made in these parts. " }), `${begin(who(t.split))} named them, and ${who(no)} said no ${ago(no.at)}:`),
    no.says ? el("div", { class: "said", text: no.says }) : null, partList(t.split.parts)) : null;
}

// partsAsk is what a person says yes to: each part with what it has to make true,
// and the button.
function partsAsk(s, n, t) {
  const p = t.split, on = judgeOf(s, t), d = draftOf("answer-" + n.id), why = ((t.writes || []).concat(t.attempts || []).find((a) => a.question === n.id) || {}).note;
  const yes = async () => {
    d.busy = true; d.error = ""; render();
    try { await call("desk_say", { problem: s.problem, answers: n.id, task: t.task, text: "yes" }); drafts.delete("answer-" + n.id); picked = t.task; await reload(); } catch (e) { d.error = e.message; d.busy = false; }
    render();
  };
  return [
    el("p", {}, `This is too big for one change. It would make it in ${p.parts.length} parts, each with tests and a change of its own:`),
    partList(p.parts),
    why ? el("div", {}, el("b", { text: "Why: " }), why) : null,
    forJudge(t).length ? el("div", {}, on ? `${begin(who(on))} looks at these parts now.` : "A second agent looks at these parts first.", p.mayAgree ? " You don't have to answer, but your yes counts at any time." : "") : null,
    p.mayAgree ? el("div", { class: "chips" }, el("button", { class: "btn pri", type: "button", disabled: d.busy, text: d.busy ? "Sending…" : "Yes, make these parts", onclick: yes }),
      el("span", { class: "muted", text: "Each part then waits for an agent to write its tests." })) : null,
    p.mayAgree && d.error && !mayAnswer(n) ? el("div", { class: "banner err", role: "alert", text: d.error }) : null,
  ];
}

// partsBox is an item's parts in its panel, or for a part, the item that it is
// part of.
function partsBox(s, t) {
  const up = t.partOf && s.tasks.find((x) => x.task === t.partOf), out = [];
  if (up) {
    const at = (up.parts || []).indexOf(t.task) + 1;
    out.push(el("div", { class: "fact" }, el("div", {}, at ? `Part ${at} of ${up.parts.length} of ` : "Part of ", openTask(up.task, up.title || up.task)),
      waitsForPart(t) ? el("div", {}, "Nobody can start on it before ", t.waitsFor.flatMap((id, i) => [i ? (i === t.waitsFor.length - 1 ? " and " : ", ") : "", openTask(id, nameOf(s, id))]), t.waitsFor.length === 1 ? " is done." : " are done.") : null));
  }
  out.push(refusedBox(t));
  if (inParts(t)) {
    const yes = t.split && t.split.agreed;
    out.push(el("h3", { text: "Its parts" }), el("p", { class: "muted", text: `${partsDone(s, t)}.${isDone(t) ? "" : " The item is done once all of them are."}` + (yes ? ` ${begin(who(yes))} said yes to them ${ago(yes.at)}${yes.says ? ":" : "."}` : "") }),
      yes && yes.says ? el("div", { class: "said", text: yes.says }) : null,
      el("ol", { class: "parts" }, t.parts.map((id) => { const x = s.tasks.find((y) => y.task === id); return el("li", {}, openTask(id, nameOf(s, id)), x ? el("span", { class: "muted", text: " " + (drawnName[stateOf(x)] || x.state).toLowerCase() }) : null); })));
  }
  return out;
}
