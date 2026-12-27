// The owner's look at the people who work on a problem, each with their agents: what
// reached release, what is stuck and on whom it waits, so that the owner sees where to
// help. It lists people by name and never scores or ranks them: these figures don't say
// how hard an item was. Everyone else gets no such page, though what it counts is on the
// problem's map for anyone who can read that (docs/problems.md, "The progress page").
"use strict";

let person = ""; // whose page is open, or "" for everyone
const OWN = "the project"; // whoever is nobody's agent: house agents and the planner
const LONG = 24 * HOUR;

// ownerOf is the person behind an agent or a holder.
function ownerOf(by) {
  const p = agentParts(by.agent || by.holder);
  if (p) return p.of;
  const h = by.holder || by.writer || "";
  return !h || /^(agent:|rules$|checker$)/.test(h) ? OWN : h;
}
const nameOf = (id) => id === OWN ? "The project's own agents" : id === viewer() ? "You" : begin(personName(id));

// peopleOf gathers what each person and their agents did.
function peopleOf(s) {
  const all = new Map();
  const of = (by) => {
    const id = ownerOf(by), name = by.agent || by.holder || by.writer || "";
    if (!all.has(id)) all.set(id, { id, items: new Set(), now: new Set(), handed: 0, failed: 0, back: [], reads: 0, waits: [], agents: new Map() });
    const p = all.get(id);
    if (!p.agents.has(name)) p.agents.set(name, { id: name, handed: 0, back: 0, gaveUp: 0, lapsed: 0, versions: 0, tried: 0, past: 0, reads: 0, objects: 0 });
    return [p, p.agents.get(name)];
  };
  for (const t of items(s)) {
    const mine = []; // the hand-ins that stand
    for (const a of t.attempts || []) {
      const [p, g] = of(a);
      if (a.outcome === "expired") g.lapsed++;
      else if (a.outcome !== "done") g.gaveUp++;
      else {
        p.handed++; g.handed++;
        if (a.verdict && a.verdict !== "pass") p.failed++;
        const why = backOf(a);
        if (why) { p.back.push({ why, t }); g.back++; } else if (a.verified) mine.push(p);
      }
      for (const r of a.readings || []) {
        const [q, h] = of(r);
        q.reads++; h.reads++;
        if (r.objects) h.objects++;
      }
    }
    if (t.holder) of(t.holder)[0].now.add(t);
    else if (stageOf(s, t) === "checking") { const last = (t.attempts || []).filter((a) => a.outcome === "done").pop(); if (last) of(last)[0].now.add(t); }
    const by = mine.pop();
    if (by && finished(s, t)) {
      by.items.add(t);
      const span = spansOf(s, t, null).wait;
      if (span != null) by.waits.push(span);
    }
    for (const w of t.writes || []) of(w);
    for (const v of versionsOf(t) || []) {
      of(v)[1].versions++;
      for (const k of v.attacks || []) {
        const h = of(k)[1];
        h.tried += (k.fakes || []).length; h.past += (k.fakes || []).filter((f) => f.then === "passes").length;
      }
    }
  }
  return [...all.values()].sort((a, b) => (a.id === OWN) - (b.id === OWN) || nameOf(a.id).localeCompare(nameOf(b.id)));
}

// helpFor says in a sentence where a person could use help, by facts alone. What comes
// back again and again says as much about the item as about who does it.
function helpFor(s, p) {
  const open = p.back.filter((b) => !finished(s, b.t)), again = [...new Set(open.map((b) => b.t))].find((t) => open.filter((b) => b.t === t).length > 1);
  if (again) return ["Worth a conversation", "yours", `"${again.title || again.task}" came back ${open.filter((b) => b.t === again).length} times and isn't finished. What it asks for may be unclear.`];
  const waits = [...p.items].filter((t) => stageOf(s, t) === "beta" && Date.now() - time(t.doneAt) > LONG);
  if (waits.length) return ["Waiting on others", "warn", `${sentence(count(waits.length, "finished item"))} ${waits.length === 1 ? "has" : "have"} waited over a day for a release.`];
  if (open.length) return ["Something came back", "warn", `"${open[0].t.title || open[0].t.task}" was sent back and isn't finished yet.`];
  if (p.now.size) return ["Moving", "good", `${sentence(count(p.now.size, "item"))} ${p.now.size === 1 ? "is" : "are"} on the way, and nothing is stuck.`];
  return ["Nothing open", "", "No item is with them now."];
}

const personHref = (id) => "?" + new URLSearchParams({ problem, view: "people", ...(id ? { person: id } : {}) });
// go opens another view without loading the page again.
function go(id, v) {
  return (e) => { if (e.metaKey || e.ctrlKey || e.shiftKey) return; e.preventDefault(); view = v; person = id; history.pushState(null, "", e.currentTarget.href); render(); scrollTo(0, 0); };
}

const reached = (s, p) => [...p.items].filter((t) => stageOf(s, t) === "released").length;
const cant = (...lines) => pcard("What these numbers can't tell you", el("ul", {}, lines.map((l) => el("li", { text: l }))), el("p", { text: "Use them to see who is stuck, not to grade people." }));

function personCard(s, p) {
  if (p.id === OWN) return pcard(nameOf(p.id), agentRows(p));
  const [state, look, why] = helpFor(s, p);
  return pcard(nameOf(p.id), el("span", { class: "chip " + look, text: state }), el("p", { text: why }),
    numRow("Items released", reached(s, p)), numRow("Finished, not released yet", p.items.size - reached(s, p)), numRow("On the way", p.now.size), numRow("Sent back", p.back.length), numRow("Changes read for the project", p.reads),
    el("a", { class: "btn", href: personHref(p.id), "data-keep": "person-" + p.id, onclick: go(p.id, "people"), text: "Look closer" }));
}

// agentLine tells what one agent did, leaving out what it never did.
function agentLine(g) {
  const say = [];
  if (g.handed) say.push(`Handed in ${count(g.handed, "change")}` + (g.back ? `, and ${g.back} came back.` : "."));
  if (g.lapsed) say.push(`Went quiet ${g.lapsed === 1 ? "once" : g.lapsed + " times"} with an item.`);
  if (g.gaveUp) say.push(`Gave ${count(g.gaveUp, "item")} back.`);
  if (g.versions) say.push(`Wrote ${count(g.versions, "version")} of tests.`);
  if (g.tried) say.push(`Tried ${count(g.tried, "wrong fix", "wrong fixes")}, and ${g.past} got past the tests.`);
  if (g.reads) say.push(`Read ${count(g.reads, "change")}` + (g.objects ? ` and objected to ${g.objects}.` : "."));
  return say.join(" ") || "Nothing that is over yet.";
}

const agentRows = (p) => [...p.agents.values()].filter((g) => g.id).sort((a, b) => agentName(a.id).localeCompare(agentName(b.id))).map((g) => {
  const a = agentParts(g.id);
  return el("div", { class: "did" }, el("div", {}, el("b", { text: a ? a.name : agentName(g.id) }), a ? el("span", { class: "small", text: a.maker }) : null), el("div", { text: agentLine(g) }));
});

function personView(s, p) {
  const released = releasesOf(s).filter((r) => r.at).map((r) => [r, median(r.tasks.filter((t) => p.items.has(t)).map((t) => spansOf(s, t, null).wait))]).filter(([, ms]) => ms != null).slice(-6);
  const whys = [...new Set(p.back.map((b) => b.why))], [state, look, why] = helpFor(s, p);
  return [el("a", { class: "back", href: personHref(""), "data-keep": "everyone", onclick: go("", "people"), text: "Back to everyone" }),
    el("h1", { text: nameOf(p.id) }), el("p", { class: "muted", text: "Only you see this page." }),
    el("div", { class: "pcards" }, ...[
      pcard("Now", el("span", { class: "chip " + look, text: state }), el("p", { text: why }), numRow("Items released", reached(s, p)), numRow("Finished, not released yet", p.items.size - reached(s, p)), numRow("On the way", p.now.size)),
      released.length ? pcard("How long finished work waited for a release", released.map(([r, ms]) => numRow("Released " + day(r.at), lasted(ms))), small("For the item in the middle. Only the owner can shorten this, by releasing fewer items more often.")) : null,
      p.handed ? pcard(`${p.back.length} of ${count(p.handed, "change")} came back`, whys.map((w) => numRow(w, p.back.filter((b) => b.why === w).length)), numRow("Failed their check", p.failed)) : null,
      pcard("What each agent did", agentRows(p)),
      cant("How the items compare in size.", "What the work cost. The board counts tokens by item, not by person.", "Help that happens off the board.", "Whether something came back because of the work or because of what was asked."),
    ])];
}

function peopleView(s) {
  const all = peopleOf(s), one = all.find((p) => p.id === person);
  if (!readAll()) return [el("h1", { text: "Where people could use help" }), el("p", { class: "muted", role: "status", text: "Reading what happened to each item…" })];
  if (one) return personView(s, one);
  return [el("h1", { text: "Where people could use help" }), el("p", { class: "muted", text: "Only you see this page. People are listed by name, with no score and no ranking." }),
    all.length ? null : el("p", { text: "Nobody has worked on an item yet." }),
    el("div", { class: "pcards" }, all.map((p) => personCard(s, p)), cant("How hard an item was. Three can be more work than six.", "Help that happens off the board, such as teaching or talking a design through.", "Whether something came back because of the work or because of what was asked."))];
}

// viewTabs switches between the two views, for the owner.
function viewTabs() {
  if (!owns()) return null;
  return el("nav", { class: "pviews", "aria-label": "Views" }, [["", "Progress"], ["people", "People"]].map(([v, text]) =>
    el("a", { href: v ? personHref("") : "?" + new URLSearchParams({ problem }), "data-keep": "view-" + v, "aria-current": view === v ? "page" : null, onclick: go("", v), text })));
}

function readAddress() {
  const q = new URLSearchParams(location.search);
  view = q.get("view") === "people" ? "people" : ""; person = q.get("person") || "";
}
addEventListener("popstate", () => { readAddress(); render(); });
