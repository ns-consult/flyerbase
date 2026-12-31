// The agents page: what a person's own agents do, what needs them, and where testers and
// attackers disagree, with a box to send the next attacker somewhere. A guest sees
// everybody's agents. What it works out is in gaps.js, the box in ../problems/angles.js.
// Uses ../shared/common.js and ../shared/live.js.
"use strict";

let problems = [], problem = "", got = null; // desk_status' answer, with desk_locks' cards
let live = false, stopFeed = null, following = "", heardFeed = "", lastRead = 0;
let stories = new Map(), storyWas = new Map(), storiesLeft = 0, storiesMissed = false, allStories = false;
let everybody = false, closedToo = false, shownAgent = "", shownItem = "", steered = "";
const DAY = 24 * 60 * MINUTE, KEPT = "flyerbase.desk.stories.";

// What angles.js asks of its page.
const LAST_NOTES = 3, drafts = new Map();
function draftOf(key) {
  if (!drafts.has(key)) drafts.set(key, { text: "", busy: false, error: "" });
  return drafts.get(key);
}
const canSay = () => { const p = problems.find((x) => x.id === problem); return tools.has("desk_say") && !!p && !!p.works; };
const shared = (id) => (got.agents || []).filter((a) => agentName(a.agent) === agentName(id)).length > 1;
const reload = () => load();

const owns = () => (problems.find((p) => p.id === problem) || {}).owns === true;
const nameOf = (id) => agentName(id, shared(id));
const titled = (t) => t.title || t.task;
const counted = (n, one, many) => `${n} ${n === 1 ? one : many || one + "s"}`;
const lasts = (ms) => ms < 60 * MINUTE ? counted(Math.max(1, Math.round(ms / MINUTE)), "minute") : ms < 2 * DAY ? counted(Math.round(ms / (60 * MINUTE)), "hour") : counted(Math.round(ms / DAY), "day");
const mapLink = (t, text) => el("a", { href: "../problems/?" + new URLSearchParams({ problem, task: t.task }), text });
const isMine = (a) => !!viewer() && a.holder === viewer();
const mineOnly = () => !everybody && (got.agents || []).some(isMine);
const agentsShown = () => (got.agents || []).filter((a) => a.seat !== "person" && (mineOnly() ? isMine(a) : isMine(a) || time(a.seen) > Date.now() - 2 * DAY));
const askedBy = (a) => (got.notes || []).filter((n) => n.question && !n.answered && n.agent === a.agent && n.holder === a.holder);
const spent = (n) => /all the tokens that my person lets them take/.test(n.text);

// nowText is what an agent does now, or why it doesn't: a sentence, and a word for its lane.
function nowText(a) {
  const does = { working: "Makes a change", attacking: "Attacks tests", "writing-tests": "Writes tests", reading: "Reads a change", judging: "Judges an objection", "judging-split": "Judges an item's parts", "drafting-idea": "Drafts an idea" }[a.doing];
  if (does) return [does, ""];
  if (a.doing) return ["Waits for work", ""];
  if (askedBy(a).some(spent)) return ["Used the tokens it was allowed", "out of tokens"];
  if (askedBy(a).length) return ["Asks something", "asks"];
  const mine = (x) => !!x && x.agent === a.agent;
  if (got.tasks.some((t) => t.state === "checking" && mine((t.attempts || []).slice(-1)[0]))) return ["Waits for the checker", ""];
  const seen = time(a.seen || (a.last && a.last.at));
  if (a.last && a.last.did === "lapsed") return [`Stopped answering ${ago(seen)}`, "stopped"];
  return Date.now() - seen < AWAKE ? ["Between two pieces of work", ""] : [`Quiet, seen ${ago(seen)}`, ""];
}

// needsYou is what waits for the reader: each a title, what there is to it, and where to go.
function needsYou(waits) {
  const out = [];
  for (const w of waits.filter((x) => x.for > PATIENT && !x.ready)) {
    const maker = (agentParts(w.by) || {}).maker, own = w.may.filter((a) => !viewer() || isMine(a));
    out.push({ title: `Tests have waited ${lasts(w.for)} for an attacker`, t: w.t,
      text: `"${titled(w.t)}". ${begin(nameOf(w.by))} wrote them${maker ? ` with ${maker}` : ""}, so another maker's agent has to attack them. ` +
        (own.length ? `None that may is awake: ${own.map((a) => `${nameOf(a.agent)} (${nowText(a)[0].toLowerCase()})`).join(", ")}.` : "No such agent works on this board."),
      copy: own.length ? `flyerbase desk review -problem ${problem}` : "" });
  }
  for (const t of got.tasks) {
    if (!t.released) for (const r of unanswered(t)) out.push({ bad: true, title: t.hold && t.hold.fault ? "Held: a proven fault that lets something through" : "A proven fault that nobody has judged", t, ...(t.hold && t.hold.fault ? { href: "../release/?" + new URLSearchParams({ problem }) + "#look-" + t.task, go: "Decide" } : {}), text: `"${titled(t)}". ${begin(nameOf(r.agent))} read the change, and its test shows this: ${faultIn(r.says)}` });
  }
  for (const a of got.agents || []) {
    if (viewer() && !isMine(a) && !owns()) continue;
    for (const n of askedBy(a)) out.push({ title: spent(n) ? `${begin(nameOf(a.agent))} used the tokens it was allowed` : `${begin(nameOf(a.agent))} asks something`, text: `${begin(ago(n.at))}, it wrote: "${startOf(n.text.replace(/^At \d{4}-\d\d-\d\d \d\d:\d\dZ /, ""))}"`, href: "../problems/?" + new URLSearchParams({ problem }) + "#q-" + n.id, go: "Answer it" });
  }
  return out;
}

function needBox(n) {
  return el("section", { class: "mneed" + (n.bad ? " bad" : "") }, el("h2", { text: n.title }), el("p", { text: n.text }),
    n.copy ? el("p", { class: "muted", text: "To wake one, run this where it works:" }) : null, n.copy ? el("code", { text: n.copy }) : null,
    el("div", { class: "chips" }, n.copy ? copyButton("Copy the command", () => n.copy, "Copied") : null, n.t ? mapLink(n.t, "Open the item") : null, n.href ? el("a", { class: "btn", href: n.href, text: n.go }) : null));
}

const kindsOf = (s) => s.untested ? kinds.filter(([k]) => k === "change") : kinds;
const kinds = [["tests", "writes tests"], ["attack", "attacks tests"], ["change", "makes a change"], ["read", "reads a change"]];
const didIt = { tests: "Wrote tests", attack: "Attacked tests", change: "Made a change", read: "Read a change" };

function lane(a, work, from, now) {
  const id = a.id || a.agent, [says, flag] = nowText(a), open = shownAgent === id, at = (x) => Math.min(100, (100 * (x - from)) / (now - from));
  const track = el("span", { class: "track", "aria-hidden": "true" }, work.map((w) => {
    const point = w.kind === "attack" || w.kind === "read", i = el("i", { class: "k-" + w.kind });
    i.style.left = (point ? Math.min(98, Math.max(2, at(w.start))) : at(w.start)) + "%";
    if (!point) i.style.width = Math.max(0.7, at(w.end) - at(w.start)) + "%";
    return i;
  }), flag ? el("em", { text: flag }) : null);
  return [el("button", { class: "lane", type: "button", "aria-expanded": open ? "true" : "false", "data-keep": "lane-" + id, onclick: () => { shownAgent = open ? "" : id; render(); } },
    el("span", {}, el("b", { text: mineOnly() ? agentParts(a.agent) ? agentParts(a.agent).name : a.agent : begin(nameOf(a.agent)) }), el("small", { text: says })), track), open ? agentPanel(a, id, work) : null];
}

function agentPanel(a, id, work) {
  const last = work.slice().sort((x, y) => y.end - x.end).slice(0, 5), on = a.doing && a.task && got.tasks.find((t) => t.task === a.task);
  const d = draftOf("to-" + id), may = canSay() && (owns() || isMine(a)), notes = (got.notes || []).filter((n) => n.to === id && n.holder === viewer()).sort((x, y) => time(y.at) - time(x.at)).slice(0, 1);
  const go = el("button", { class: "btn pri", type: "button", "data-keep": "tell-go-" + id, text: d.busy ? "Sending…" : "Send", onclick: async () => {
    d.busy = true; d.error = ""; render();
    try { await call("desk_say", { problem, to: id, text: d.text.trim() }); drafts.delete("to-" + id); await load(); } catch (e) { d.error = e.message; d.busy = false; }
    render();
  } });
  const ready = () => { go.disabled = d.busy || !d.text.trim(); };
  ready();
  return el("div", { class: "mpanel" },
    el("div", { class: "muted", text: [a.model, agentClient(a.agent) ? "signed in as " + agentClient(a.agent) : ""].filter(Boolean).join(" · ") }),
    on ? el("div", {}, "Now on ", mapLink(on, titled(on))) : null,
    last.length ? el("ul", {}, last.map((w) => el("li", {}, didIt[w.kind] + ": ", mapLink(w.t, titled(w.t))))) : el("div", { text: "No work in the last 24 hours." }),
    notes.map((n) => el("div", { class: "muted", text: `You wrote ${ago(n.at)}: "${n.text}"${n.read ? ", read " + ago(n.read) : ", not read yet"}` })),
    may ? [el("textarea", { rows: 2, maxlength: 1000, "aria-label": "Tell " + nameOf(a.agent) + " something", placeholder: "Tell it something", "data-keep": "tell-" + id, disabled: d.busy, text: d.text, oninput: (e) => { d.text = e.target.value; ready(); } }),
      d.error ? el("div", { class: "banner err", role: "alert", text: d.error }) : null,
      el("div", { class: "chips" }, go, got.visibility === "public" ? el("span", { class: "muted", text: "Anyone can read what you write here." }) : null)] .flat() : null);
}

function agentsCard(now) {
  const from = now - DAY, work = workOf(got, stories, from, now), list = agentsShown().slice().sort((a, b) => !!b.doing - !!a.doing || time(b.seen) - time(a.seen));
  const clock = (t) => new Date(t).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  return el("section", { class: "card mcard" }, el("h2", { text: `${mineOnly() ? "Your agents" : "The agents"}, the last 24 hours` }),
    (got.agents || []).some(isMine) ? el("div", { class: "chips" }, [[false, "Yours"], [true, "Everybody's"]].map(([all, text]) => el("button", { class: "btn", type: "button", "aria-pressed": everybody === all ? "true" : "false", "data-keep": "who-" + all, text, onclick: () => { everybody = all; render(); } }))) : null,
    el("div", { class: "mkey" }, kindsOf(got).map(([k, text]) => el("span", {}, el("i", { class: "k-" + k, "aria-hidden": "true" }), text))),
    el("div", {}, ...list.flatMap((a) => lane(a, work.get(a.agent) || [], from, now)).filter(Boolean)),
    el("div", { class: "maxis", "aria-hidden": "true" }, el("span", { text: clock(from) }), el("span", { text: clock(now - DAY / 2) }), el("span", { text: "now" })),
    sessionStorage.getItem(TOKEN) && !config.project ? el("a", { href: "../devices/", text: "Your devices and their limits" }) : null);
}

// steerCard is where a person says what an agent should try next, for the items where one still can.
function steerCard() {
  const list = got.tasks.filter((t) => t.triesNext);
  if (!list.length) return null;
  return el("section", { class: "card mcard", id: "steer" }, el("h2", { text: "Send an attacker somewhere" }),
    el("p", { text: "Pick an item and say how you would break it. The next agent that comes to it tries that." }),
    el("div", {}, list.map((t) => {
      const open = steered === t.task, n = (t.angles || []).length;
      return el("div", { class: "gap" }, el("button", { type: "button", "aria-expanded": open ? "true" : "false", "data-keep": "steers-" + t.task, onclick: () => { steered = open ? "" : t.task; render(); } },
        el("b", { text: titled(t) }), el("span", { class: "muted", text: (t.triesNext === "attack" ? "Next, an agent attacks its tests" : "Next, an agent reads its change") + (n ? `. ${counted(n, "idea")} so far` : "") })),
        open ? el("div", { class: "mpanel" }, anglesBox(got, t), mapLink(t, "Open the item")) : null);
    })));
}

const marks = [["open", "still gets past"], ["unknown", "nobody knows"], ["closed", "got past, caught since"], ["caught", "caught at once"]];

// gapSays is an item's standing in a sentence, and how good that is.
function gapSays(g) {
  if (g.faults.length) return ["open", `${g.open ? `${counted(g.open, "wrong fix", "wrong fixes")} still ${g.open === 1 ? "gets" : "get"} past. ` : ""}A reader proved a fault, and nobody judged it.`];
  if (g.open) return ["open", `${counted(g.open, "wrong fix", "wrong fixes")} still ${g.open === 1 ? "gets" : "get"} past.`];
  if (g.wait) return ["unknown", `No attacker yet, for ${lasts(g.wait.for)}.`];
  if (g.unknown) return ["unknown", `For ${counted(g.unknown, "wrong fix", "wrong fixes")} nobody knows whether the tests catch ${g.unknown === 1 ? "it" : "them"} now.`];
  return ["closed", g.closed ? `${g.closed} got past, and ${g.closed === 1 ? "it is" : "all are"} caught now.` : "The tests caught every one."];
}

function gapRow(g) {
  const open = shownItem === g.t.task, [how, says] = gapSays(g), order = ["open", "unknown", "closed", "caught"];
  const tried = g.fakes.filter((f) => f.wrong && f.mark !== "caught").sort((a, b) => order.indexOf(a.mark) - order.indexOf(b.mark));
  return el("div", { class: "gap" },
    el("button", { type: "button", "aria-expanded": open ? "true" : "false", "data-keep": "gap-" + g.t.task, onclick: () => { shownItem = open ? "" : g.t.task; render(); } },
      el("b", { text: titled(g.t) }), el("span", { class: "says m-" + how, text: says }),
      el("span", { class: "marks" }, g.story.map((v, i) => [v, i]).filter(([v]) => v.attacks.some((a) => a.fakes.some((f) => f.mark))).map(([v, i]) => el("span", {}, `v${i + 1} `, v.attacks.flatMap((a) => a.fakes).filter((f) => f.mark).map((f) => el("i", { class: "mark-" + f.mark })))))),
    open ? el("div", { class: "mpanel" },
      g.faults.map((r) => el("p", {}, el("b", { text: `${begin(nameOf(r.agent))} proved ${ago(r.at)}: ` }), faultIn(r.says), g.t.released ? el("span", { class: "muted", text: " It went out in a release. The board doesn't know whether it was mended since." }) : null)),
      tried.length ? el("b", { text: "What attackers tried" }) : null,
      tried.length ? el("ul", { class: "tried" }, tried.slice(0, 6).map((f) => el("li", {}, el("i", { class: "mark-" + f.mark }), el("span", {}, f.wrong, " ", el("span", { class: "muted", text: nameOf(f.agent) }))))) : null,
      tried.length > 6 ? el("span", { class: "muted", text: `And ${tried.length - 6} more on the map.` }) : null,
      g.t.triesNext ? el("button", { class: "btn", type: "button", "data-keep": "steer-" + g.t.task, text: "Send an attacker here", onclick: () => { steered = g.t.task; render(); document.getElementById("steer").scrollIntoView({ block: "start" }); } }) : (g.t.released ? el("span", { class: "muted", text: "It is released, so no agent attacks its tests any more. Stronger tests take a new item." }) : null),
      mapLink(g.t, "Open the item")) : null);
}

function gapsCard(waits) {
  const all = got.tasks.map((t) => gapOf(t, stories.get(t.task), waits)).filter(Boolean).sort((a, b) => a.rank - b.rank || time(b.t.doneAt) - time(a.t.doneAt));
  const look = all.filter((g) => g.look), closed = all.filter((g) => !g.look), list = closedToo ? closed.slice(0, 20) : look;
  return el("section", { class: "card mcard" }, el("h2", { text: "Testers against attackers" }),
    el("p", { text: "An attacker writes wrong fixes, and the tests should refuse them. Each square is one wrong fix." }),
    el("p", { class: "muted", text: "One that gets past isn't a fault in the change itself. It means that no test would notice that fault." }),
    el("div", { class: "mkey" }, marks.map(([k, text]) => el("span", {}, el("i", { class: "mark-" + k, "aria-hidden": "true" }), text))),
    storiesLeft ? el("p", { class: "muted", role: "status", text: `Reading what happened to each item, ${storiesLeft} to go…` }) : storiesMissed ? el("p", { class: "muted", text: "Some items' history couldn't be read, so they are missing here." }) : null,
    el("div", { class: "chips" }, [[false, `Worth a look, ${look.length}`], [true, `Closed by the agents, ${closed.length}`]].map(([c, text]) => el("button", { class: "btn", type: "button", "aria-pressed": closedToo === c ? "true" : "false", "data-keep": "gaps-" + c, text, onclick: () => { closedToo = c; shownItem = ""; render(); } }))),
    list.length ? el("div", {}, list.map(gapRow)) : storiesLeft ? null : el("p", { text: closedToo ? "None yet." : "Nothing is open between them." }),
    closedToo && closed.length > list.length ? el("p", { class: "muted", text: `These are the newest ${list.length}.` }) : null,
    !storiesLeft && !allStories && older().length ? el("div", {}, el("p", { class: "muted", text: "This is what moved in the last 24 hours, and what is still open." }), el("button", { class: "btn", type: "button", "data-keep": "older", text: `Look at ${counted(older().length, "older item")} too`, onclick: () => { allStories = true; readStories(); render(); } })) : null);
}

function headingFor(needs) {
  const list = agentsShown(), busy = list.filter((a) => a.doing && !a.doing.startsWith("waiting")).length;
  const at = !list.length ? "No agent has worked here yet." : `${busy ? busy : "None"} of ${mineOnly() ? "your" : "the"} ${list.length} agents ${busy > 1 ? "are" : "is"} at work.`;
  return (!viewer() ? "" : needs.length ? `${needs.length === 1 ? "One thing needs" : needs.length + " things need"} you. ` : "Nothing needs you. ") + at;
}

function render() { redraw(draw); }

function draw() {
  renderWho();
  const q = problem ? "?problem=" + encodeURIComponent(problem) : "";
  for (const [id, to] of [["tomap", "problems"], ["toprogress", "progress"], ["tolocks", "locks"], ["torelease", "release"]]) tab(id).href = `../${to}/${q}`;
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); fresh(); load().then(() => { render(); followFeed(); }); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const now = Date.now(), waits = got ? waitsForAttack(got, now) : [], needs = got ? needsYou(waits) : [];
  document.getElementById("main").replaceChildren(...[
    el("div", {}, el("span", { class: "muted", text: (problems.find((p) => p.id === problem) || {}).title || problem }), " ", pick),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Its agents show here") : null,
    got ? [el("h1", { text: headingFor(needs) }), !viewer() && needs.length ? el("p", { class: "muted", text: "This waits for the people who work on it." }) : null, alertsHint(), needs.map(needBox), el("div", { class: "mcols" }, el("div", { class: "mcol" }, agentsCard(now), steerCard(), alertsCard()), got.untested ? null : gapsCard(waits))] : null,
  ].flat(3).filter((x) => x != null && x !== false));
}

function fresh() { got = null; stories = new Map(); storyWas = new Map(); storiesLeft = 0; storiesMissed = allStories = false; shownAgent = shownItem = steered = ""; }

// The items' histories change little and are many, so this tab keeps what it read.
function kept(which, all) {
  try {
    if (!all) return JSON.parse(sessionStorage.getItem(KEPT + which) || "[]");
    sessionStorage.setItem(KEPT + which, JSON.stringify(all));
  } catch { /* a browser that keeps nothing */ }
  return [];
}

// recent is whether something happened to an item in the last day, or still can. The
// desk works hard for each history, so older ones are read only when asked for.
const recent = (t) => !t.released || [...(t.writes || []), ...(t.attempts || [])].some((x) => Date.now() - time(x.ended || x.started) < DAY);
const hasStory = (t) => !!(t.spec || (t.writes || []).length || (got.cards || []).some((c) => c.task === t.task));
const older = () => got.tasks.filter((t) => hasStory(t) && !recent(t) && !stories.has(t.task));

let readingStories = false;
async function readStories() {
  if (readingStories || !got || got.untested || !(tools.has("desk_history") || tools.has("desk_attacks"))) return;
  readingStories = true;
  const asked = problem;
  // One call tells of every item, where the desk knows it.
  if (tools.has("desk_attacks")) {
    allStories = true;
    let r = null;
    try { r = await call("desk_attacks", { problem: asked }); } catch { /* said below */ }
    readingStories = false;
    if (asked !== problem) { readStories(); return; }
    if (r) stories = new Map((r.tasks || []).map((t) => [t.task, shortStory(t.versions || [])]));
    storiesMissed = !r;
    render();
    return;
  }
  if (!stories.size) for (const [task, was, story] of kept(asked)) { stories.set(task, story); storyWas.set(task, was); }
  const cards = new Map((got.cards || []).map((c) => [c.task, c.attacks || 0]));
  const was = (t) => JSON.stringify([t.state, t.spec, (t.writes || []).length, (t.attempts || []).length, cards.get(t.task)]);
  const todo = got.tasks.filter((t) => hasStory(t) && (allStories || recent(t)) && storyWas.get(t.task) !== was(t))
    .sort((a, b) => (time(b.doneAt) || Infinity) - (time(a.doneAt) || Infinity) || 0);
  let missed = 0, drawn = Date.now();
  storiesLeft = todo.length;
  await Promise.all([1, 2].map(async () => {
    for (let t = todo.shift(); t && asked === problem; t = todo.shift()) {
      try {
        const story = shortStory((await call("desk_history", { problem: asked, task: t.task })).versions || []);
        if (asked !== problem) return;
        stories.set(t.task, story); storyWas.set(t.task, was(t));
      } catch { missed++; }
      storiesLeft = todo.length;
      if (Date.now() - drawn > 3000) { drawn = Date.now(); render(); }
    }
  }));
  readingStories = false;
  if (asked !== problem) { readStories(); return; }
  storiesLeft = 0; storiesMissed = missed > 0;
  kept(asked, [...stories].map(([task, story]) => [task, storyWas.get(task), story]));
  render();
}

async function load() {
  try {
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem) { error = ""; return; }
    const asked = problem, [s, queue] = await Promise.all([call("desk_status", { problem }), call("desk_locks", { problem }).catch(() => null)]);
    if (asked !== problem) return; // another was picked meanwhile
    got = { ...s, tasks: s.tasks || [], cards: (queue && queue.cards) || [] }; error = ""; lastRead = Date.now();
    readStories();
    if (alertsOf !== problem) readAlerts().then(render);
  } catch (e) { error = e.message; }
}

let reading = false, again = false;
async function reread() {
  if (reading) { again = true; return; }
  reading = true;
  do { again = false; await load(); render(); } while (again);
  reading = false;
}

// onFeed reads the status again when a task, an agent or the branch moved.
function onFeed(f) {
  const now = JSON.stringify([f.tasks, f.agents, f.branch]);
  if (heardFeed && now !== heardFeed) { reread(); setTimeout(reread, 4000); } // what the desk reads can trail the feed
  heardFeed = now;
}

function followFeed() {
  const want = document.visibilityState === "visible" ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want; live = false; heardFeed = "";
  if (want) stopFeed = follow("v1/listen?" + new URLSearchParams({ doc: "feeds/" + want }), onFeed, (on) => { live = !!on; });
}

page.signedIn = () => "Signed in.";

addEventListener("DOMContentLoaded", async () => {
  page.start = async () => { problems = []; problem = ""; fresh(); error = ""; await load(); render(); followFeed(); };
  await loadConfig();
  await page.start();
  setInterval(() => { if (document.visibilityState === "visible" && Date.now() - lastRead > (live ? 60000 : 15000)) reread(); }, 5000);
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") reread(); followFeed(); });
});
