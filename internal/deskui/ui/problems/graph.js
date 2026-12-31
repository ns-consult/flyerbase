// The problem's graph (docs/problems.md, "The problem page"): every item on its way
// through the stages, and a line from each agent to the item that it is on. The items
// and agents are laid out by the style sheet; the lines are measured from where those
// ended up, so that a phone and a wide screen share all of this.
// Uses ../shared/common.js, agentsNow, agentId and clock from agents.js, areaOf and the
// like from parts.js, and stateOf, nowText, pickTask and render from problem.js.
"use strict";

let view = "graph"; // or "tiles", or "epics" where there are any
let allRows = false; // whether every item shows, on a long board
const ROWS = 14, IDLE = 4, STEP_MS = 1200;
// Where each item was drawn last, and when it moved there from where.
const drawnAt = new Map();

// stagesOf names the stages of a problem's items, in order.
function stagesOf(s) {
  if (s.untested) return ["To do", "Code", ...(s.branch ? [s.branch, "Released"] : [doneWord(s)])];
  return ["Tests", s.lockAfterAttacks ? "Attacks" : "Lock", "Code", "Check", ...(s.branch ? [s.branch, "Released"] : ["Merged"])];
}

// stageOf is the stage that an item is at.
function stageOf(s, t) {
  if (s.untested) return t.state === "merged" ? s.branch && t.released ? 3 : 2 : t.state === "open" ? 0 : 1;
  switch (t.state) {
    case "waiting-for-lock": return hasTests(t) ? 1 : 0;
    case "open": case "leased": return 2;
    case "checking": case "verified": return 3;
    case "merged": return s.branch && t.released ? 5 : 4;
    default: return 0;
  }
}

// sentBack says that the last hand-in failed its check or was turned down, and the
// item is back with the agents.
function sentBack(t) {
  const a = (t.attempts || []).filter((x) => !stopped(x) && x.specHash === t.specHash).pop();
  return (t.state === "open" || t.state === "leased") && !!a && (!!a.rejected || a.outcome === "done" && a.verdict === "fail");
}

const kindOf = { "writing-tests": "write", attacking: "attack", working: "work", reading: "read", judging: "read", "judging-split": "read" };
const kindText = { write: "writes tests", attack: "attacks tests", work: "writes code", read: "reviews" };

// helpersOf is every agent to draw, those at work first, with the items that each
// one is on. Who holds an item counts even if the desk doesn't list it as an agent.
function helpersOf(s) {
  const by = new Map(agentsNow(s).map((a) => [agentId(a), { id: agentId(a), a, on: [] }]));
  const put = (h, task, kind) => {
    const known = [...by.values()].find((x) => x.a.agent === h.agent && x.a.holder === h.holder), id = known ? known.id : h.agent || h.holder;
    if (!known) by.set(id, { id, a: { ...h, id }, on: [] });
    const on = by.get(id).on;
    if (!on.some((x) => x.task === task)) on.push({ task, kind });
  };
  for (const t of s.tasks) {
    if (t.holder) put(t.holder, t.task, "work");
    if (t.writing) put(t.writing, t.task, "write");
  }
  for (const h of by.values()) if (h.a.task && kindOf[h.a.doing] && !h.on.some((x) => x.task === h.a.task)) h.on.push({ task: h.a.task, kind: kindOf[h.a.doing] });
  const all = [...by.values()], seenAt = (h) => new Date(h.a.seen || (h.a.last && h.a.last.at) || 0);
  const busy = all.filter((h) => h.on.length || h.a.doing), idle = all.filter((h) => !h.on.length && !h.a.doing).sort((x, y) => seenAt(y) - seenAt(x));
  return { shown: [...busy, ...idle.slice(0, IDLE)], more: Math.max(0, idle.length - IDLE) };
}

function helperNode(s, h) {
  const a = h.a, waits = h.on.length || a.doing ? null : waitsOn(s, a), kind = h.on.length ? h.on[0].kind : "", since = a.seen || (a.last && a.last.at);
  return el("div", { class: "gagent" + (kind ? " k-" + kind : a.doing ? " ready" : " idle"), "data-agent": h.id },
    el("b", { text: who(a) }), agentParts(a.agent) ? el("span", { class: "gkind", text: agentParts(a.agent).maker }) : null,
    el("span", { text: kind ? kindText[kind] + (h.on.length > 1 ? `, ${h.on.length} items` : "") : a.doing ? "waits for work" : waits && since && Date.now() - new Date(since) < 3600000 ? waits.short : since ? "seen " + ago(since) : "not here now" }));
}

// itemRow is one item on its way: what it is, what happens to it now, and its line of
// stages with the marker where it is. foe says that an agent attacks its tests, which
// its state doesn't.
function itemRow(s, t, stages, busy, foe) {
  const at = stageOf(s, t), st = stateOf(t), key = s.problem + "/" + t.task, was = drawnAt.get(key), n = stages.length;
  if (!was) drawnAt.set(key, { at, from: at, when: 0 });
  else if (was.at !== at) drawnAt.set(key, { at, from: was.at, when: Date.now() });
  const rail = el("span", { class: "gline" });
  rail.style.left = rail.style.right = 50 / n + "%";
  const over = at === n - 1 && isDone(t), pos = (i) => (100 * (i + 0.5)) / n + "%";
  const fill = el("span", { class: "gfill" }), mark = el("span", { class: `gmark s-${st}${busy ? " busy" : ""}${foe ? " foe" : ""}${checkOf(s, t.task) ? " tested" : ""}`, "data-task": t.task, text: st === "attention" ? "!" : over || t.state === "verified" ? "✓" : "" });
  fill.style.width = `calc(${pos(at)} - ${50 / n}%)`; fill.style.left = pos(0);
  mark.style.left = pos(at);
  const d = drawnAt.get(key), gone = Date.now() - d.when;
  if (gone < STEP_MS && !matchMedia("(prefers-reduced-motion: reduce)").matches) {
    const how = { duration: STEP_MS, easing: "cubic-bezier(.3, 0, .2, 1)" };
    // Drawn again on the way: go on from there.
    mark.animate([{ left: pos(d.from) }, { left: pos(at) }], how).currentTime = gone;
    fill.animate([{ width: `calc(${pos(d.from)} - ${50 / n}%)` }, { width: fill.style.width }], how).currentTime = gone;
  }
  // The arc goes from where it was sent back to where it is.
  const weak = needsStronger(t), back = weak || sentBack(t) ? el("span", { class: "gback", "aria-hidden": "true" }) : null;
  if (back) { back.style.left = pos(at); back.style.width = 100 / n + "%"; }
  return el("button", { type: "button", class: "grow" + (picked === t.task ? " on" : "") + (over ? " over" : ""), "data-keep": "item-" + t.task, "aria-pressed": picked === t.task ? "true" : "false", onclick: () => pickTask(t.task) },
    el("span", { class: "gname" }, el("b", { text: t.title || t.task }), el("span", { class: "gnow" + (st === "attention" ? " bad" : ""), text: nowText(s, t) + (back && !weak ? ", after it was sent back" : "") })),
    el("span", { class: "gtrack", role: "img", "aria-label": `Stage ${at + 1} of ${n}: ${stages[at]}` }, rail, fill, back,
      stages.map((_, i) => { const x = el("span", { class: "gstop" + (i < at || over ? " past" : "") }); x.style.left = pos(i); return x; }), mark));
}

// graphBox is the whole graph: the agents, the checker and the items.
function graphBox(s) {
  const stages = stagesOf(s), { shown, more } = helpersOf(s);
  // What is made in parts goes by its parts, and what is off the board isn't on its way.
  const items = realTasks(s).filter((t) => t.state !== "closed");
  const on = new Set(shown.flatMap((h) => h.on.map((x) => x.task)));
  const foes = new Set(shown.flatMap((h) => h.on.filter((x) => x.kind === "attack").map((x) => x.task)));
  for (const c of checkerOn(s)) on.add(c.task);
  const weight = (t) => on.has(t.task) ? 0 : isDone(t) && !waitsToGoOut(t) && stateOf(t) !== "to-merge" && stateOf(t) !== "to-look" ? 3 : stateOf(t) === "attention" || stateOf(t) === "to-look" ? 1 : 2;
  const sorted = items.map((t, i) => [t, i]).sort(([a, i], [b, j]) => weight(a) - weight(b) || stageOf(s, b) - stageOf(s, a) || i - j).map(([t]) => t);
  const list = allRows || sorted.length <= ROWS + 2 ? sorted : sorted.slice(0, ROWS);
  // Agents stand in the order of their items, so that few lines cross.
  const row = (h) => h.on.length ? Math.min(...h.on.map((x) => { const i = list.findIndex((t) => t.task === x.task); return i < 0 ? ROWS : i; })) : Infinity;
  shown.sort((x, y) => row(x) - row(y) || (y.a.doing ? 1 : 0) - (x.a.doing ? 1 : 0));
  const line = items.filter((t) => inLine(s, t)).length, waits = line === 1 ? "waits" : "wait";
  const checked = checkerOn(s).filter((c) => s.tasks.some((t) => t.task === c.task)), one = checked.length === 1 && checked[0];
  const box = el("section", { class: "card gbox" + (s.untested ? " unchecked" : ""), "aria-label": "The items on their way" },
    el("div", { class: "gagents" }, shown.length ? shown.map((h) => helperNode(s, h)) : el("div", { class: "gagent idle" }, el("b", { text: "No agent yet" }), el("span", { text: "one shows here once it joins" })),
      more ? el("span", { class: "muted", text: `and ${more} more` }) : null),
    s.untested ? null : el("div", { class: "gcheck" }, el("div", { class: "gagent" + (checked.length ? " k-check" : " ready"), "data-agent": "checker" }, el("b", { text: "Checker" }),
      el("span", { text: checked.length ? (one ? "runs the tests" + (one.steps ? `, ${one.step} of ${one.steps}` : "") : `checks ${checked.length} items at once`) + (line ? ` · ${line} ${waits}` : "") : line ? `${line} ${waits} for it` : "checks each hand-in" }))),
    el("div", { class: "gitems" },
      el("div", { class: "ghead", "aria-hidden": "true" }, el("span", {}), el("span", { class: "gstages" }, stages.map((name, i) => {
        const k = items.filter((t) => stageOf(s, t) === i).length;
        return el("span", { class: k ? "some" : "" }, name, k ? el("b", { text: String(k) }) : null);
      }))),
      list.map((t) => itemRow(s, t, stages, on.has(t.task), foes.has(t.task))),
      list.length < sorted.length || allRows && sorted.length > ROWS + 2 ? el("button", { type: "button", class: "btn", "data-keep": "all-items", text: allRows ? "Show fewer" : `Show all ${sorted.length} items`, onclick: () => { allRows = !allRows; render(); } }) : null));
  box.links = [...shown.flatMap((h) => h.on.map((x) => ({ from: h.id, ...x }))), ...checked.map((c) => ({ from: "checker", task: c.task, kind: "check" }))];
  if (grown) grown.disconnect();
  grown = new ResizeObserver(() => drawLinks(box));
  grown.observe(box);
  return box;
}
let grown = null;

// drawLinks draws a line from each agent to the marker of the item that it is on.
// What an agent does flows to the item, and a hand-in flows to the checker.
function drawLinks(box) {
  const NS = "http://www.w3.org/2000/svg", o = box.getBoundingClientRect();
  const make = (tag, attrs) => { const e = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v); return e; };
  const items = box.querySelector(".gitems").getBoundingClientRect();
  const svg = make("svg", { class: "glinks", width: Math.round(o.width), height: Math.round(o.height), "aria-hidden": "true" });
  const still = matchMedia("(prefers-reduced-motion: reduce)").matches;
  for (const l of box.links) {
    const a = box.querySelector(`[data-agent="${CSS.escape(l.from)}"]`), m = box.querySelector(`[data-task="${CSS.escape(l.task)}"]`);
    if (!a || !m) continue;
    const p = a.getBoundingClientRect(), row = m.parentElement.getBoundingClientRect();
    // The marker may still be on its way, so its end is read from its style.
    const x2 = row.left - o.left + (row.width * parseFloat(m.style.left)) / 100, y2 = row.top + row.height / 2 - o.top;
    const above = p.right > items.left && p.left < items.right, right = !above && p.left > row.left;
    const x1 = (above ? p.left + Math.min(p.width / 2, 60) : right ? p.left : p.right) - o.left, y1 = (above ? p.bottom : p.top + p.height / 2) - o.top;
    const bend = Math.max(24, Math.min(90, above ? (y2 - y1) / 2 : Math.abs(x2 - x1) / 2));
    const d = above ? [x1, y1, x1, y1 + bend, x2, y2 - bend - 10, x2, y2 - 11] : [x1, y1, x1 + (right ? -bend : bend), y1, x2 + (right ? bend : -bend), y2 - (right ? 0 : 34), x2 + (right ? 11 : 0), y2 - (right ? 0 : 11)];
    const path = (q) => `M${q[0]} ${q[1]} C${q[2]} ${q[3]}, ${q[4]} ${q[5]}, ${q[6]} ${q[7]}`;
    svg.append(make("path", { d: path(d), class: "k-" + l.kind }));
    if (still) continue;
    const flow = l.kind === "check" ? [6, 7, 4, 5, 2, 3, 0, 1].map((i) => d[i]) : d;
    for (const begin of ["0s", "-0.8s"]) {
      const c = make("circle", { r: 4, class: "k-" + l.kind });
      c.append(make("animateMotion", { dur: "1.6s", begin, repeatCount: "indefinite", path: path(flow) }));
      svg.append(c);
    }
  }
  const old = box.querySelector(":scope > .glinks");
  if (old) old.replaceWith(svg); else box.prepend(svg);
  svg.setCurrentTime(performance.now() / 1000); // the dots go on where they were
}

// viewPick switches between the graph and the tiles by area, or by epic where the problem
// has any.
function viewPick() {
  const now = view === "epics" && !hasEpics(status) ? "tiles" : view;
  const b = (v, text) => el("button", { type: "button", class: "vbtn", "aria-pressed": now === v ? "true" : "false", text, onclick: () => { view = v; render(); } });
  return el("div", { class: "views", role: "group", "aria-label": "How to show the items" }, b("graph", "Graph"), hasEpics(status) ? b("epics", "By epic") : null, b("tiles", "By area"));
}
