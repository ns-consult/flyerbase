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
  done: "Done",
  verified: "Verified",
};
const mapOrder = ["verified", "done", "checking", "working", "open", "attention"];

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

function summaryLine(counts, total, paceText) {
  if (!total) return "No tasks on the board yet. A run's goal shows up here as soon as the lead plans it.";
  const done = counts.verified + counts.done;
  const parts = [`${done} of ${total} ${counts.verified ? "verified" : "done"}.`];
  const busy = [counts.working && `${counts.working} being worked`, counts.checking && `${counts.checking} being checked`,
    counts.open && `${counts.open} open`].filter(Boolean);
  if (busy.length) parts.push(busy.join(", ") + ".");
  if (counts.attention) parts.push(`${counts.attention} ${counts.attention === 1 ? "needs" : "need"} you.`);
  if (paceText) parts.push(paceText);
  return parts.join(" ");
}

// TaskMap keeps what it showed last, so a tile whose state changed pops
// once, and the picked tile stays picked across refreshes.
class TaskMap {
  constructor(spec) {
    this.spec = spec;
    this.seen = new Map(); // task id -> state shown last
    this.picked = null;
    this.root = el("section", { class: "taskmap" });
  }

  update(board) {
    const now = Date.now();
    const all = board.filter((t) => t.status !== "note");
    const goals = new Map(all.filter(isGoal).map((t) => [t.id, t]));
    const tasks = all.filter((t) => !isGoal(t));
    const counts = Object.fromEntries(Object.keys(mapStates).map((k) => [k, 0]));
    const groups = new Map();
    for (const t of tasks) {
      const st = mapState(t, this.spec);
      counts[st]++;
      const a = areaOf(t, goals);
      if (!groups.has(a)) groups.set(a, []);
      groups.get(a).push({ t, st });
    }
    if (this.picked && !tasks.some((t) => t.id === this.picked)) this.picked = null;
    if (!this.picked) {
      const first = tasks.find((t) => mapState(t, this.spec) === "attention") || tasks.find((t) => t.status === "claimed");
      this.picked = first ? first.id : null;
    }

    const fresh = new Set();
    for (const { t, st } of [...groups.values()].flat()) {
      const before = this.seen.get(t.id);
      if (before && before !== st) fresh.add(t.id);
      this.seen.set(t.id, st);
    }

    const legend = el("div", { class: "legend" }, mapOrder.filter((k) => counts[k] || k !== "done").map((k) =>
      el("span", {}, el("i", { class: "sw s-" + k, "aria-hidden": "true" }), `${mapStates[k]} ${counts[k]}`)));
    const total = tasks.length;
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
          const who = st === "working" && t.claim ? t.claim.agent : st === "attention" ? "needs you" : mapStates[st].toLowerCase();
          const b = el("button", { type: "button", class: `tile s-${st}${fresh.has(t.id) ? " pop" : ""}${this.picked === t.id ? " on" : ""}`,
            "aria-pressed": this.picked === t.id ? "true" : "false", title: `${t.topic || t.id}: ${mapStates[st]}` },
            el("b", { text: t.topic || t.id }), el("span", { text: who }));
          b.addEventListener("click", () => { this.picked = t.id; this.update(board); });
          return b;
        })));
    }));

    const sel = tasks.find((t) => t.id === this.picked);
    this.root.replaceChildren(
      el("p", { class: "mapsum", text: summaryLine(counts, total, pace(tasks, this.spec, now)) }),
      total ? bar : null,
      total ? legend : null,
      el("div", { class: "mapwrap" },
        total ? grid : el("div", { class: "empty", text: "Nothing to show yet." }),
        sel ? this.detail(sel) : null));
  }

  detail(t) {
    const st = mapState(t, this.spec);
    const why = attentionOf(t);
    const fix = t.attention && t.attention.suggestedFix;
    const v = t.verification;
    const lines = [
      t.claim && t.status === "claimed" && `${t.claim.agent} has it; lease ends ${ago(t.claim.expiresAt)}`,
      t.dependsOn && t.dependsOn.length && `Waits for ${t.dependsOn.join(", ")}`,
      t.brief && t.brief.boundaries && `Boundaries: ${t.brief.boundaries}`,
      v && `${v.verdict} by ${v.agent}${v.findings ? ": " + String(v.findings).slice(0, 300) : ""}`,
      t.release && `Released by ${t.release.agent}: ${t.release.reason}${t.release.details ? ", " + String(t.release.details).slice(0, 300) : ""}`,
      `Last change ${ago(t.updated)}${t.author ? ", posted by " + t.author : ""}`,
    ].filter(Boolean);
    const brief = t.brief && (t.brief.objective || t.brief.goal);
    return el("aside", { class: "tdetail", "aria-live": "polite" },
      el("div", { class: "row" }, el("span", { class: "chip s-" + st, text: mapStates[st] }), t.role && el("span", { class: "muted", text: "role " + t.role })),
      el("h3", { text: t.topic || t.id }),
      brief && el("p", { class: "muted", text: String(brief) }),
      why && el("div", { class: "why" }, el("b", { text: "Why it needs you" }), el("span", { text: why }), fix && el("span", { text: "Suggested fix: " + fix })),
      el("ul", {}, lines.map((l) => el("li", { text: l }))),
      t.result != null && el("div", { class: "mono muted", text: JSON.stringify(t.result).slice(0, 240) }));
  }
}
