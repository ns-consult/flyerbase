// Task map for a swarm page: every task on the board as a tile, grouped by
// area, coloured by where it is in its life, animated as it moves. Plain
// DOM like app.js; every value from the API is set with textContent.
"use strict";

// One state per tile. "attention" wins over the others: a task can be open
// and still need a person (a worker said its spec seems wrong, or the
// desk set attention on it).
const mapStates = {
  attention: "Needs you",
  working: "Being worked",
  checking: "Being checked",
  open: "Open",
  halted: "Stopped",
  done: "Done",
  verified: "Verified",
};
const mapOrder = ["verified", "done", "checking", "working", "open", "halted", "attention"];

// needsWho is who a task that needs a person is waiting on: "you" for the
// owner, "the owner" in the public view, where nobody looking can fix it.
let needsWho = "you";
function viewAsVisitor(visitor) {
  needsWho = visitor ? "the owner" : "you";
  mapStates.attention = visitor ? "Waiting on the owner" : "Needs you";
}
function needsLine(count) {
  if (needsWho === "you") return `${count === 1 ? "needs" : "need"} you`;
  return `${count === 1 ? "is" : "are"} waiting on the owner`;
}

function attentionOf(t) {
  if (t.attention) return t.attention.reason || "needs a person";
  if (t.release && t.release.reason === "spec_seems_wrong") return `${t.release.agent || "a worker"} says the spec seems wrong`;
  if (t.status === "rejected") return "the verifier rejected it";
  return "";
}

function mapState(t, spec) {
  if (attentionOf(t)) return "attention";
  switch (t.status) {
    case "verified": return "verified";
    case "claimed": return "working";
    case "done": return spec.verify ? "checking" : "done";
    default: return "open";
  }
}

// isGoal: a run's goal document, or anything the lead has planned.
const isGoal = (t) => t.id.startsWith("run-") || t.rounds > 0;

function areaOf(t, goals) {
  const a = (t.brief && t.brief.area) || (t.data && typeof t.data === "object" && t.data.area);
  if (a) return String(a);
  const g = t.parent && goals.get(t.parent);
  return g ? g.topic || g.id : t.parent || (t.role ? `Role ${t.role}` : "Tasks");
}

// pace estimates time left from how fast tasks finished in the last 30
// minutes. It says nothing until at least two have.
function pace(tasks, spec, now) {
  const finished = (t) => (t.status === "verified" || (!spec.verify && t.status === "done"));
  const recent = tasks.filter((t) => finished(t) && now - new Date(t.updated).getTime() < 30 * 60e3);
  const left = tasks.filter((t) => !finished(t)).length;
  if (!left || recent.length < 2) return "";
  const first = Math.min(...recent.map((t) => new Date(t.updated).getTime()));
  const perMin = recent.length / Math.max(1, (now - first) / 60e3);
  const mins = Math.ceil(left / perMin);
  return mins < 90 ? `At this pace, about ${mins} min left.` : `At this pace, about ${Math.round(mins / 60)} h left.`;
}

// endedLine says which runs ended with work left on the map, and why.
const endedWhy = { BudgetExhausted: "ran out of tokens", Stopped: "was stopped", Failed: "failed", Succeeded: "is over" };
function endedLine(runs) {
  if (!runs.length) return "";
  if (runs.length > 1) return `${runs.length} runs ended with work left.`;
  return `The run ${runs[0].name} ${endedWhy[runs[0].status.phase] || "ended"} before the rest was done.`;
}

function summaryLine(counts, total, paceText) {
  if (!total) return "No tasks on the board yet. A run's goal shows up here as soon as the lead plans it.";
  const done = counts.verified + counts.done;
  const parts = [`${done} of ${total} ${counts.verified ? "verified" : "done"}.`];
  const busy = [counts.working && `${counts.working} being worked`, counts.checking && `${counts.checking} being checked`,
    counts.open && `${counts.open} open`, counts.halted && `${counts.halted} stopped`].filter(Boolean);
  if (busy.length) parts.push(busy.join(", ") + ".");
  if (counts.attention) parts.push(`${counts.attention} ${needsLine(counts.attention)}.`);
  if (paceText) parts.push(paceText);
  return parts.join(" ");
}

// TaskMap keeps what it showed last, so a tile whose state changed pops
// once, and the picked tile stays picked across refreshes.
class TaskMap {
  constructor(spec) {
    this.realSpec = spec;
    this.spec = spec;
    this.real = [];
    this.runs = [];
    this.sample = null; // a SampleRun while the sample replays
    this.seen = new Map(); // task id -> state shown last
    this.picked = null;
    // The graph is for swarms with a lead or a verifier; tiles otherwise.
    this.view = spec.lead || spec.verify ? "graph" : "tiles";
    this.root = el("section", { class: "taskmap" });
  }

  // update draws the board; while the sample replays and the board has no
  // tasks of its own, it draws the sample instead.
  update(board, runs = this.runs) {
    this.real = board;
    this.runs = runs || [];
    const own = board.some((t) => t.status !== "note" && !isGoal(t));
    if (this.sample && own) this.stopSample();
    if (this.sample) { this.spec = SAMPLE.spec; board = this.sample.board(); }
    else this.spec = this.realSpec;
    // A run that ended gets no more model calls, so what it left unfinished
    // is stopped, whatever the board still says. Its tasks carry its
    // correlation; one added by hand later has its own and stays live.
    this.ended = new Map(this.sample ? [] : this.runs.filter((r) => r.status && r.status.correlation && finalPhases.includes(r.status.phase))
      .map((r) => [r.status.correlation, r]));
    const now = Date.now();
    const all = board.filter((t) => t.status !== "note");
    const goals = new Map(all.filter(isGoal).map((t) => [t.id, t]));
    const tasks = all.filter((t) => !isGoal(t));
    const counts = Object.fromEntries(Object.keys(mapStates).map((k) => [k, 0]));
    const groups = new Map();
    for (const t of tasks) {
      const st = this.stateOf(t);
      counts[st]++;
      const a = areaOf(t, goals);
      if (!groups.has(a)) groups.set(a, []);
      groups.get(a).push({ t, st });
    }
    if (this.picked && !tasks.some((t) => t.id === this.picked)) this.picked = null;
    if (!this.picked) {
      const first = tasks.find((t) => this.stateOf(t) === "attention") || tasks.find((t) => t.status === "claimed");
      this.picked = first ? first.id : null;
    }

    const fresh = new Set();
    for (const { t, st } of [...groups.values()].flat()) {
      const before = this.seen.get(t.id);
      if (before && before !== st) fresh.add(t.id);
      this.seen.set(t.id, st);
    }

    const legend = el("div", { class: "legend" }, mapOrder.filter((k) => counts[k] || (k !== "done" && k !== "halted")).map((k) =>
      el("span", {}, el("i", { class: "sw s-" + k, "aria-hidden": "true" }), `${mapStates[k]} ${counts[k]}`)));
    const total = tasks.length;
    const left = [...new Set(tasks.filter((t) => this.stateOf(t) === "halted").map((t) => this.ended.get(t.correlation)))];
    const finished = counts.verified + counts.done;
    const bar = el("div", { class: "mapbar", role: "img", "aria-label": `${finished} of ${total} finished` },
      mapOrder.filter((k) => counts[k]).map((k) => { const s = el("span", { class: "s-" + k }); s.style.width = (100 * counts[k] / total) + "%"; return s; }));

    // Tiles keep their place as they change: oldest posted first.
    const key = (x) => x.t.postedAt || x.t.id;
    for (const items of groups.values()) items.sort((a, b) => key(a).localeCompare(key(b)));
    const areas = [...groups.entries()].sort((a, b) => a[0].localeCompare(b[0]));
    const grid = el("div", { class: "areas" }, areas.map(([name, items]) => {
      const fin = items.filter((x) => x.st === "verified" || x.st === "done").length;
      return el("div", { class: "area" },
        el("h4", {}, name, el("span", { text: `${fin} of ${items.length}` })),
        el("div", { class: "tiles" }, items.map(({ t, st }) => {
          const who = st === "working" && t.claim ? t.claim.agent : st === "attention" ? needsLine(1) : mapStates[st].toLowerCase();
          const b = el("button", { type: "button", "data-keep": "task-" + t.id, class: `tile s-${st}${fresh.has(t.id) ? " pop" : ""}${this.picked === t.id ? " on" : ""}`,
            "aria-pressed": this.picked === t.id ? "true" : "false", title: `${t.topic || t.id}: ${mapStates[st]}` },
            el("b", { text: t.topic || t.id }), el("span", { text: who }));
          b.addEventListener("click", () => { this.picked = t.id; this.update(this.real); });
          return b;
        })));
    }));

    this.names = new Map(all.map((t) => [t.id, t.topic || t.id]));
    const sel = tasks.find((t) => t.id === this.picked);
    const toggle = el("div", { class: "seg", role: "group", "aria-label": "View" }, [["graph", "Graph"], ["tiles", "Tiles"]].map(([k, label]) => {
      const b = el("button", { type: "button", "data-keep": "view-" + k, "aria-pressed": this.view === k ? "true" : "false", text: label });
      b.addEventListener("click", () => { this.view = k; this.update(this.real); });
      return b;
    }));
    const body = !total ? this.emptyBox() :
      this.view === "graph" ? this.graph(tasks, goals, fresh, board) : grid;
    keepFocus(() => this.root.replaceChildren(...[
      this.sample ? this.sampleBanner() : null,
      el("p", { class: "mapsum", text: [summaryLine(counts, total, pace(tasks.filter((t) => !this.ended.has(t.correlation)), this.spec, now)), endedLine(left)].filter(Boolean).join(" ") }),
      total ? bar : null,
      total ? el("div", { class: "row maphead" }, toggle, legend) : null,
      el("div", { class: "mapwrap" + (this.view === "graph" ? " wide" : "") }, body, sel ? this.detail(sel) : null),
    ].filter((x) => x != null)));
  }

  stateOf(t) {
    const st = mapState(t, this.spec);
    return ["open", "working", "checking"].includes(st) && this.ended.has(t.correlation) ? "halted" : st;
  }

  emptyBox() {
    const b = el("button", { type: "button", class: "btn ghost", text: "Watch a sample run" });
    b.addEventListener("click", () => this.startSample());
    return el("div", { class: "empty sample-offer" },
      el("span", { text: "Nothing to show yet: no task is on this swarm's board." }),
      el("span", { text: "See what a run looks like: a recorded orchestrator and verifier working eight tasks, replayed here. It calls nothing and spends no tokens." }), b);
  }

  sampleBanner() {
    const again = el("button", { type: "button", class: "btn ghost", text: "Start over" });
    again.addEventListener("click", () => this.sample.restart());
    const stop = el("button", { type: "button", class: "btn ghost", text: "Stop the sample" });
    stop.addEventListener("click", () => { this.stopSample(); this.update(this.real); });
    return el("div", { class: "sample-banner", role: "status" },
      el("b", { text: "Sample data, not a live run." }),
      el("span", { text: "A recorded run replayed in your browser. Nothing here is this swarm's work, and it spends no tokens." }), again, stop);
  }

  startSample() {
    this.sample = new SampleRun(() => letGo().then(() => this.update(this.real)));
    this.view = "graph";
    this.picked = null;
    this.seen.clear();
    this.update(this.real);
  }

  stopSample() {
    if (this.sample) this.sample.stop();
    this.sample = null;
    this.picked = null;
    this.seen.clear();
    this.view = this.realSpec.lead || this.realSpec.verify ? "graph" : "tiles";
  }

  // graph draws the run as the backend runs it: the lead (orchestrator)
  // plans tasks in dependency order, workers pull them, and every hand-in
  // goes to the verifier, which passes it or sends it back for another try.
  graph(tasks, goals, fresh, board) {
    const NS = "http://www.w3.org/2000/svg";
    const svgEl = (tag, attrs) => { const e = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v); return e; };
    const ids = new Set(tasks.map((t) => t.id));
    const deps = (t) => (t.dependsOn || []).filter((d) => ids.has(d) && d !== t.id);
    const byId = new Map(tasks.map((t) => [t.id, t]));
    const memo = new Map();
    const depth = (t, seen = new Set()) => {
      if (memo.has(t.id)) return memo.get(t.id);
      if (seen.has(t.id)) return 0; // a cycle: draw it flat rather than loop
      seen.add(t.id);
      const d = deps(t).length ? 1 + Math.max(...deps(t).map((x) => depth(byId.get(x), seen))) : 0;
      memo.set(t.id, d);
      return d;
    };
    const PER = 8, NW = 140, NH = 40, GAP = 10, COLW = 162;
    const levels = [];
    for (const t of [...tasks].sort((a, b) => (a.postedAt || a.id).localeCompare(b.postedAt || b.id))) {
      const d = depth(t);
      (levels[d] = levels[d] || []).push(t);
    }
    const cols = [];
    for (const lv of levels.filter(Boolean)) for (let i = 0; i < lv.length; i += PER) cols.push(lv.slice(i, i + PER));
    const left = 210, colsW = cols.length * COLW;
    const lead = this.spec.lead && this.spec.lead.agent, verifier = this.spec.verify && this.spec.verify.agent;
    const W = left + colsW + (verifier ? 200 : 20);
    const rows = Math.max(...cols.map((c) => c.length));
    const workers = [...new Set(tasks.filter((t) => this.stateOf(t) === "working" && t.claim && t.claim.agent).map((t) => t.claim.agent))].slice(0, 8);
    // Room above the middle for the goal card over the orchestrator's.
    const top = Math.max(20, 150 - (rows * (NH + GAP)) / 2), midY = top + (rows * (NH + GAP)) / 2;
    // Below the tasks and the verifier's card: the lane for work sent back,
    // then the workers.
    const bottom = Math.max(top + rows * (NH + GAP), midY + (verifier ? 50 : 60)), H = bottom + (workers.length ? 118 : 36);
    let lanes = 0;
    const pos = new Map();
    cols.forEach((c, ci) => {
      const y0 = top + ((rows - c.length) * (NH + GAP)) / 2;
      c.forEach((t, i) => pos.set(t.id, { x: left + ci * COLW, y: y0 + i * (NH + GAP) }));
    });
    const leadOut = { x: 190, y: midY };
    const ver = { x: left + colsW + 18, y: midY };
    const wpos = new Map(workers.map((w, i) => [w, { x: left + i * (COLW - 5), y: H - 70 }]));
    const curve = (x1, y1, x2, y2) => { const k = Math.max(30, Math.abs(x2 - x1) / 2) * (x2 >= x1 ? 1 : -1); return `M${x1} ${y1} C${x1 + k} ${y1}, ${x2 - k} ${y2}, ${x2} ${y2}`; };
    const up = (x1, y1, x2, y2) => `M${x1} ${y1} C${x1} ${y1 - 70}, ${x2} ${y2 + 70}, ${x2} ${y2}`;
    const svg = svgEl("svg", { width: W, height: H, class: "gedges", "aria-hidden": "true" });
    const motion = !matchMedia("(prefers-reduced-motion: reduce)").matches;
    const edge = (d, cls, packet) => {
      svg.append(svgEl("path", { d, class: "edge " + cls }));
      if (packet && motion) {
        const c = svgEl("circle", { r: 4.5, class: "packet " + cls });
        c.append(svgEl("animateMotion", { dur: "1.8s", repeatCount: "indefinite", path: d }));
        svg.append(c);
      }
    };
    const box = el("div", { class: "graph" + (tasks.every((t) => ["verified", "done", "halted"].includes(this.stateOf(t))) ? " over" : "") });
    box.style.width = W + "px"; box.style.height = H + "px";
    const labels = [];
    for (const t of tasks) {
      const p = pos.get(t.id), st = this.stateOf(t);
      if (!deps(t).length && lead) edge(curve(leadOut.x, leadOut.y, p.x, p.y + NH / 2), "plan");
      for (const d of deps(t)) { const q = pos.get(d); edge(curve(q.x + NW, q.y + NH / 2, p.x, p.y + NH / 2), "dep"); }
      const holder = st === "working" && t.claim && wpos.get(t.claim.agent);
      if (holder) edge(up(holder.x + NW / 2, holder.y, p.x + NW / 2, p.y + NH), "work", true);
      if (st === "checking" && verifier) edge(curve(p.x + NW, p.y + NH / 2, ver.x, ver.y), "check", true);
      // A task on another try: the verifier sent it back only if it rejected
      // the last one; a try can also end because its worker ran out of time.
      if (t.attempts > 0 && (st === "open" || st === "working")) {
        const back = verifier && t.lastTry !== "lapsed";
        if (back) {
          // Down from the verifier, along a lane under the tasks, and up the
          // gap beside the task, so it crosses no card.
          const lane = bottom + 12 + (lanes++ % 3) * 7, gx = p.x + NW + 11, ny = p.y + NH / 2, vx = ver.x + 40, r = 8;
          edge(`M${vx} ${ver.y} V${lane - r} Q${vx} ${lane} ${vx - r} ${lane} H${gx + r} Q${gx} ${lane} ${gx} ${lane - r} V${ny + r} Q${gx} ${ny} ${p.x + NW} ${ny}`, "back", true);
        }
        const l = el("div", { class: "glabel" + (back ? "" : " late"), text: back ? `sent back, try ${t.attempts + 1}` : `ran out of time, try ${t.attempts + 1}` });
        l.style.left = p.x + 6 + "px"; l.style.top = p.y - 12 + "px";
        labels.push(l);
      }
      if (st === "attention" && lead) edge(curve(leadOut.x, leadOut.y + 50, p.x, p.y + NH / 2), "attn");
    }
    const nodes = tasks.map((t) => {
      const p = pos.get(t.id), st = this.stateOf(t);
      const b = el("button", { type: "button", "data-keep": "task-" + t.id, class: `gnode s-${st}${fresh.has(t.id) ? " pop" : ""}${this.picked === t.id ? " on" : ""}`,
        title: `${t.topic || t.id}: ${mapStates[st]}`, "aria-pressed": this.picked === t.id ? "true" : "false", text: t.topic || t.id });
      b.style.left = p.x + "px"; b.style.top = p.y + "px"; b.style.width = NW + "px"; b.style.height = NH + "px";
      b.addEventListener("click", () => { this.picked = t.id; this.update(this.real); });
      return b;
    });
    const card = (cls, kicker, name, lines, x, y, w) => {
      const c = el("div", { class: "gcard " + cls }, el("div", { class: "kicker", text: kicker }), el("b", { text: name }), lines.map((l) => el("div", { text: l })));
      c.style.left = x + "px"; c.style.top = y + "px"; c.style.width = w + "px";
      return c;
    };
    // Several runs can share a board: show the newest goal that has tasks here.
    const newest = [...goals.values()].sort((a, b) => String(b.postedAt || "").localeCompare(String(a.postedAt || "")));
    const goal = newest.find((g) => tasks.some((t) => t.parent === g.id)) || newest[0];
    const verified = tasks.filter((t) => t.status === "verified").length;
    const back = tasks.filter((t) => t.rejected > 0 || (t.verification && t.verification.verdict === "rejected")).length;
    const over = tasks.every((t) => ["verified", "done", "halted"].includes(this.stateOf(t)));
    const checking = tasks.filter((t) => this.stateOf(t) === "checking").length;
    const cards = [
      goal && card("goal", "GOAL", goal.topic || goal.id, [], 0, Math.max(0, midY - 150), 190),
      lead && card("lead", "ORCHESTRATOR", lead, [goal && goal.rounds ? `Planned ${tasks.length} tasks in ${goal.rounds} round${goal.rounds > 1 ? "s" : ""}` : `${tasks.length} tasks on the board`,
        over ? "Nothing left to plan" : "Replans when work is rejected or released"], 0, midY - 50, 190),
      verifier && card("ver", "VERIFIER", verifier, [checking ? `Checking ${checking} hand-in${checking > 1 ? "s" : ""}` : over ? "Nothing left to check" : "Waiting for hand-ins",
        `${verified} passed, ${back} sent back`], ver.x, midY - 60, 170),
      ...workers.map((w) => { const p = wpos.get(w); const on = tasks.find((t) => this.stateOf(t) === "working" && t.claim && t.claim.agent === w);
        return card("worker", "WORKER", w, [on ? "on " + (on.topic || on.id) : ""], p.x, p.y, NW); }),
    ].filter(Boolean);
    box.append(svg, ...cards, ...nodes, ...labels);
    // Shrink the whole graph to fit the panel, down to 70%, so the verifier
    // stays in view on a laptop; past that it scrolls sideways.
    const fit = el("div", { class: "graphfit" }, box);
    const scroll = el("div", { class: "graphscroll" }, fit);
    const size = () => {
      const avail = scroll.clientWidth - 24;
      const k = avail > 0 ? Math.max(0.7, Math.min(1, avail / W)) : 1;
      box.style.transform = k < 1 ? `scale(${k})` : "";
      fit.style.width = W * k + "px"; fit.style.height = H * k + "px";
    };
    if (this.fitter) this.fitter.disconnect();
    this.fitter = new ResizeObserver(size);
    this.fitter.observe(scroll);
    return scroll;
  }

  detail(t) {
    const st = this.stateOf(t);
    const why = attentionOf(t);
    const run = st === "halted" && this.ended.get(t.correlation);
    const rejected = t.rejected || 0, lapsed = (t.attempts || 0) - rejected;
    const tries = (k) => `${k} earlier ${k > 1 ? "tries" : "try"}`;
    const fix = t.attention && t.attention.suggestedFix;
    const v = t.verification;
    const lines = [
      run && `Not finished: the run ${run.name} ${endedWhy[run.status.phase] || "ended"}`,
      // Visitors don't get the lease's end or who wrote a verdict.
      t.claim && t.claim.agent && t.status === "claimed" && (run ? `${t.claim.agent} had it last`
        : `${t.claim.agent} has it` + (t.claim.expiresAt ? `; lease ends ${ago(t.claim.expiresAt)}` : "")),
      rejected > 0 && `${tries(rejected)} sent back by the verifier`,
      lapsed > 0 && `${tries(lapsed)} ran out of time before a hand-in`,
      t.dependsOn && t.dependsOn.length && `Waits for ${t.dependsOn.map((d) => this.names.get(d) || d).join(", ")}`,
      t.brief && t.brief.boundaries && `Boundaries: ${t.brief.boundaries}`,
      v && v.verdict && `${v.verdict[0].toUpperCase()}${v.verdict.slice(1)}${v.agent ? " by " + v.agent : ""}${v.findings ? ": " + String(v.findings).slice(0, 300) : ""}`,
      t.release && `Released${t.release.agent ? " by " + t.release.agent : ""}: ${t.release.reason}${t.release.details ? ", " + String(t.release.details).slice(0, 300) : ""}`,
      `Last change ${ago(t.updated)}${t.author ? ", posted by " + t.author : ""}`,
    ].filter(Boolean);
    const brief = t.brief && (t.brief.objective || t.brief.goal);
    return el("aside", { class: "tdetail", "aria-live": "polite" },
      el("div", { class: "row" }, el("span", { class: "chip s-" + st, text: mapStates[st] }), t.role && el("span", { class: "muted", text: "role " + t.role })),
      el("h3", { text: t.topic || t.id }),
      brief && el("p", { class: "muted", text: String(brief) }),
      why && el("div", { class: "why" }, el("b", { text: needsWho === "you" ? "Why it needs you" : "Why it waits on the owner" }), el("span", { text: why }), fix && el("span", { text: "Suggested fix: " + fix })),
      el("ul", {}, lines.map((l) => el("li", { text: l }))),
      t.result != null && el("div", { class: "mono muted", text: JSON.stringify(t.result).slice(0, 240) }));
  }
}
