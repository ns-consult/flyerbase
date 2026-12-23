// Flyerbase console. Plain DOM, no build step: every value from the API is
// set with textContent, never as HTML.
"use strict";

const main = document.getElementById("main");
// show replaces the page, skipping parts that have nothing to show.
const show = (...parts) => main.replaceChildren(...parts.filter((p) => p != null && p !== false));
let overview = null;
let feed = null; // EventSource of the open swarm page
let refresh = null;

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else e.setAttribute(k, v);
  }
  for (const k of kids.flat()) if (k != null && k !== false && k !== "") e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  return e;
}

async function send(path, body) {
  const r = await fetch(path, { method: "POST", body: body ? JSON.stringify(body) : "",
    headers: { "Content-Type": "application/json", "X-Flyerbase-Console": "1" } });
  if (!r.ok) throw new Error((await r.text()).trim() || r.status);
  return r.json();
}

async function get(path) {
  const r = await fetch(path, { headers: { Accept: "application/json" } });
  if (!r.ok) throw new Error(`${path}: ${r.status} ${await r.text()}`);
  return r.json();
}

function ago(t) {
  if (!t) return "";
  const s = Math.round((Date.now() - new Date(t).getTime()) / 1000);
  if (s < 0) return "in " + span(-s);
  return span(s) + " ago";
}
function span(s) {
  if (s < 60) return s + "s";
  if (s < 3600) return Math.round(s / 60) + "m";
  if (s < 86400) return Math.round(s / 3600) + "h";
  return Math.round(s / 86400) + "d";
}
const n = (x) => Number(x || 0).toLocaleString();
const clock = (t) => new Date(t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });

function state(s) { return el("span", { class: "dot s-" + s, title: s, "aria-label": s }); }

function errors(list) {
  return list && list.length ? el("div", { class: "errors", role: "alert" }, "Some parts could not be read: ", list.join("; ")) : null;
}

function budget(b) {
  if (!b) return el("p", { class: "muted", text: "No shared budget" });
  const pct = Math.min(100, Math.round((100 * b.used) / b.limit));
  const m = el("div", { class: "meter" + (pct >= 100 ? " full" : pct >= 80 ? " hot" : ""), role: "meter",
    "aria-valuenow": pct, "aria-valuemin": 0, "aria-valuemax": 100, "aria-label": "Budget used" }, el("span"));
  m.firstChild.style.width = pct + "%";
  return el("div", {}, m, el("div", { class: "muted" },
    `${n(b.used)} of ${n(b.limit)} tokens this ${b.window} window, resets ${ago(b.resetsAt)}`));
}

function setNav(active) {
  for (const a of document.querySelectorAll(".nav nav a")) a.classList.toggle("on", a.dataset.nav === active);
}

function renderNav() {
  document.getElementById("env").textContent = `${overview.project} / ${overview.env}`;
  const box = document.getElementById("nav-swarms");
  box.replaceChildren(...(overview.swarms.length ? overview.swarms.map((s) =>
    el("a", { href: "#/swarms/" + encodeURIComponent(s.name), "data-nav": "swarm:" + s.name },
      s.name, el("span", { class: "muted", text: `${s.ready}/${s.members.length}` }))) :
    [el("div", { class: "empty", text: "None configured" })]));
}

// renderViewer says who is looking: a visitor gets the public view and a
// sign-in link, the owner their email and a sign-out button. The server
// refuses changes from anyone but the owner either way.
function renderViewer(v) {
  const box = document.getElementById("viewer");
  if (!box) return;
  if (v.canWrite && v.signOutUrl) {
    const out = el("button", { type: "button", class: "link", text: "Sign out" });
    out.addEventListener("click", async () => {
      await fetch(v.signOutUrl, { method: "POST", headers: { "X-Flyerbase-Console": "1" } });
      location.reload();
    });
    box.replaceChildren(el("span", { class: "muted", text: "Signed in as " + v.email }), " ", out);
  } else if (!v.canWrite && v.signInUrl) {
    box.replaceChildren(el("span", { class: "muted", text: "Public view. Only the owner can change things." }), " ",
      el("a", { href: v.signInUrl, text: "Sign in" }));
  } else {
    box.replaceChildren();
  }
}

async function loadOverview() {
  overview = await get("api/overview");
  const foot = document.querySelector(".nav-foot");
  if (foot && overview.launch) foot.textContent = "Swarm runs launch and stop here. Everything else goes through manifests and Argo CD.";
  renderViewer(overview.viewer || {});
  viewAsVisitor(!!overview.viewer && overview.viewer.canWrite === false);
  renderNav();
  return overview;
}

function serviceTable(services) {
  if (!services.length) return el("p", { class: "empty", text: "No services found. The console needs list access to Deployments and Functions in its namespace." });
  return el("table", {}, el("thead", {}, el("tr", {}, ["", "Name", "Kind", "Ready", "Detail"].map((h) => el("th", { text: h })))),
    el("tbody", {}, services.map((s) => el("tr", {},
      el("td", {}, state(s.state)), el("td", { class: "mono", text: s.name }), el("td", { text: s.kind }),
      el("td", { text: s.state === "idle" ? "scaled to zero" : `${s.ready}/${s.desired}` }),
      el("td", { class: "muted", text: s.detail || s.url || "" })))));
}

async function pageOverview() {
  setNav("overview");
  const o = await loadOverview();
  const inbox = el("div", { class: "empty", text: "Checking what needs a person…" });
  inboxView(o).then((v) => inbox.replaceWith(v)).catch(() => inbox.remove());
  const counts = {};
  for (const s of o.services) counts[s.state] = (counts[s.state] || 0) + 1;
  show(
    el("h1", { text: "Overview" }),
    el("p", { class: "sub", text: `Project ${o.project}, env ${o.env}, namespace ${o.namespace}` }),
    errors(o.errors),
    inbox,
    el("h2", { text: "Swarms" }),
    o.swarms.length ? el("div", { class: "grid" }, o.swarms.map((s) => el("a", { class: "card", href: "#/swarms/" + encodeURIComponent(s.name) },
      el("h3", {}, state(s.ready === s.members.length ? "ready" : s.ready ? "progressing" : "down"), s.name),
      el("div", { class: "muted", text: `${s.members.length} agents: ${s.members.join(", ")}` }),
      budget(s.budget),
      el("div", { class: "row" }, s.running ? el("span", { class: "pill", text: `${s.running} running` }) : null,
        ["open", "claimed", "done"].map((k) => el("span", { class: "pill", text: `${s.board[k] || 0} ${k}` })))))) :
      el("p", { class: "empty", text: "No swarms. Add one under modelgw.swarms in the env's values." }),
    el("h2", {}, "Services ", el("span", { class: "muted", text: Object.entries(counts).map(([k, v]) => `${v} ${k}`).join(", ") })),
    serviceTable(o.services));
}

async function pageServices() {
  setNav("services");
  const o = await loadOverview();
  show(el("h1", { text: "Services" }),
    el("p", { class: "sub", text: "Flyerbase Deployments and Functions in this env, as Kubernetes reports them." }),
    errors(o.errors), serviceTable(o.services));
}

// teamLine says who plans and who checks, when the swarm has a lead or a verifier.
function teamLine(spec) {
  const parts = [];
  if (spec.lead) parts.push(`${spec.lead.agent} leads: plans each goal into at most ${spec.lead.maxTasks || 20} tasks over ${spec.lead.maxRounds || 3} rounds`);
  if (spec.verify) parts.push(`${spec.verify.agent} verifies each ${spec.verify.per || "goal"}` + (spec.verify.required ? "; only verified work counts" : ""));
  return parts.length ? el("p", { class: "sub", text: parts.join(". ") + "." }) : null;
}

function taskCard(t) {
  const claim = t.claim && t.status === "claimed" ? `claimed by ${t.claim.agent}, lease ends ${ago(t.claim.expiresAt)}` : null;
  const plan = [t.parent && `part of ${t.parent}`, t.dependsOn && t.dependsOn.length && `waits for ${t.dependsOn.join(", ")}`,
    t.rounds && `${t.rounds} plan${t.rounds > 1 ? "s" : ""}`, t.stalls && `${t.stalls} setback${t.stalls > 1 ? "s" : ""} in a row`,
    t.stalled && "stalled: waiting for a replan", t.attempts && `${t.attempts} earlier attempt${t.attempts > 1 ? "s" : ""}`].filter(Boolean).join(" · ");
  const v = t.verification;
  const cap = t.brief && t.brief.maxTokens;
  const earlier = (t.attemptTokens || []).filter((n) => n > 0);
  const spend = [t.tokens && `${t.tokens.toLocaleString()} tokens` + (cap ? ` of ${cap.toLocaleString()}` : ""),
    !t.tokens && cap && `cap ${cap.toLocaleString()} tokens`,
    earlier.length && `earlier attempts ${earlier.map((n) => n.toLocaleString()).join(", ")}`].filter(Boolean).join(" · ");
  return el("div", { class: "task" },
    el("b", { text: t.topic || t.id }),
    el("div", { class: "meta" }, [t.role && `role ${t.role}`, t.author && `by ${t.author}`, ago(t.updated)].filter(Boolean).join(" · ")),
    plan && el("div", { class: "meta", text: plan }),
    t.brief && t.brief.boundaries && el("div", { class: "meta", text: `boundaries: ${t.brief.boundaries}` }),
    claim && el("div", { class: "meta", text: claim }),
    spend && el("div", { class: "meta", text: spend }),
    t.result != null && el("div", { class: "meta mono", text: JSON.stringify(t.result).slice(0, 160) }),
    v && el("div", { class: "meta", text: `${v.verdict} by ${v.agent}: ${String(v.findings || "").slice(0, 200)}` }),
    t.release && el("div", { class: "meta", text: `released by ${t.release.agent}: ${t.release.reason}, ${String(t.release.details || "").slice(0, 200)}` }));
}

// Columns follow the task lifecycle. Verified, rejected, released, paused
// and canceled appear once tasks reach them; anything else is shared notes.
function boardView(tasks) {
  const label = { open: "Open", claimed: "Claimed", done: "Done", verified: "Verified", rejected: "Rejected", released: "Released", paused: "Paused", canceled: "Canceled", note: "Notes" };
  const cols = { open: [], claimed: [], done: [] };
  for (const t of tasks) {
    const k = label[t.status] ? t.status : "note";
    (cols[k] = cols[k] || []).push(t);
  }
  const order = Object.keys(label).filter((k) => cols[k]);
  if (!cols.note) order.push("note"), (cols.note = []);
  const board = el("div", { class: "board" }, order.map((k) => el("div", { class: "col" },
    el("h4", {}, label[k], el("span", { text: cols[k].length })),
    cols[k].length ? cols[k].slice(0, 25).map(taskCard) : el("div", { class: "empty", text: "Nothing here" }))));
  board.style.gridTemplateColumns = `repeat(${order.length}, minmax(190px, 1fr))`;
  return board;
}

function sessionsTable(sessions) {
  if (!sessions.length) return el("p", { class: "empty", text: "No sessions yet." });
  return el("table", {}, el("thead", {}, el("tr", {}, ["Agent", "Session", "State", "Turns", "Tools", "Tokens", "Last"].map((h) => el("th", { text: h })))),
    el("tbody", {}, sessions.slice(0, 50).map((s) => el("tr", {},
      el("td", { class: "mono", text: s.agent }), el("td", { class: "mono", text: s.id.slice(0, 18), title: s.id }),
      el("td", {}, el("span", { class: "row" }, state(!s.outcome ? "progressing" : s.outcome === "done" ? "ready" : "down"),
        (s.outcome || "running") + (s.shadow ? " (shadow)" : ""))),
      el("td", { text: s.turns }), el("td", { text: s.tools }), el("td", { text: n(s.tokens) }),
      el("td", { class: "muted", text: ago(s.updated), title: s.reason || "" })))));
}

const finalPhases = ["Succeeded", "Failed", "BudgetExhausted", "Stopped"];
function phaseState(p) {
  if (p === "Succeeded") return "ready";
  if (p === "Failed" || p === "BudgetExhausted") return "down";
  if (p === "Stopped") return "idle";
  return "progressing";
}

function runsTable(runs, onStop) {
  if (!runs.length) return el("p", { class: "empty", text: overview.launch ? "No runs yet. Launch one with a goal above, or apply a SwarmRun." : "No runs yet." });
  return el("table", { class: "runs" }, el("thead", {}, el("tr", {}, ["Run", "Goal", "Phase", "Tasks", "Sessions", "Tokens", "Started", ""].map((h) => el("th", { text: h })))),
    el("tbody", {}, runs.map((r) => {
      const st = r.status || {};
      const phase = st.phase || "Pending";
      const tasks = Object.entries(st.tasks || {}).map(([k, v]) => `${v} ${k}`).join(", ") || "none";
      const cap = r.spec.budget && r.spec.budget.tokens ? ` / ${n(r.spec.budget.tokens)}` : "";
      const stop = onStop && !finalPhases.includes(phase) && !r.spec.stop ?
        el("button", { class: "btn small", type: "button", text: "Stop" }) : null;
      if (stop) stop.addEventListener("click", () => onStop(r.name, stop));
      return el("tr", {},
        el("td", { class: "mono", text: r.name }),
        el("td", {}, el("div", { text: r.spec.goal.text }), r.spec.goal.doneWhen ? el("div", { class: "muted", text: "Done when: " + r.spec.goal.doneWhen }) : null),
        el("td", {}, el("span", { class: "row" }, state(phaseState(phase)), phase + (r.spec.stop && !finalPhases.includes(phase) ? " (stopping)" : "")),
          st.reason ? el("div", { class: "muted", text: st.reason }) : null,
          st.stalls && !finalPhases.includes(phase) ? el("div", { class: "muted", text: `${st.stalls} setback${st.stalls > 1 ? "s" : ""} in a row` }) : null),
        el("td", { text: tasks }), el("td", { text: st.sessions || 0 }), el("td", { text: n(st.tokens) + cap }),
        el("td", { class: "muted", text: ago(st.startedAt || r.created) }), el("td", {}, stop));
    })));
}

function launchForm(d, onDone) {
  const goal = el("textarea", { id: "goal", rows: 2, required: true, maxlength: 4000, placeholder: "Check this week's flyers for double-booked venues" });
  const done = el("input", { id: "done", maxlength: 2000, placeholder: "Every flyer has a check result" });
  const role = el("select", { id: "role" }, (d.spec.roles || []).map((r) => el("option", { value: r.name, text: r.name })));
  const tokens = el("input", { id: "tokens", type: "number", min: 0, step: 1000, placeholder: "no cap" });
  const msg = el("span", { class: "muted", role: "status" });
  const btn = el("button", { class: "btn", type: "submit", text: "Launch" });
  const form = el("form", { class: "launch card" },
    el("label", { for: "goal", text: "Goal" }), goal,
    el("div", { class: "launch-row" },
      el("div", {}, el("label", { for: "done", text: "Done when" }), done),
      d.spec.lead ? el("div", {}, el("label", { text: "Goes to" }), el("div", { class: "mono", text: `${d.spec.lead.agent} (lead)` }))
        : el("div", {}, el("label", { for: "role", text: "Goes to role" }), role),
      el("div", {}, el("label", { for: "tokens", text: "Token cap" }), tokens)),
    el("div", { class: "row" }, btn, msg));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    btn.disabled = true; msg.textContent = "Launching…";
    try {
      const r = await send("api/swarms/" + encodeURIComponent(d.name) + "/runs",
        { goal: goal.value, doneWhen: done.value, role: d.spec.lead ? "" : role.value, tokens: Number(tokens.value || 0) });
      msg.textContent = `Launched ${r.name}. The goal is posted on the board within a few seconds.`;
      goal.value = ""; done.value = "";
      onDone();
    } catch (err) { msg.textContent = "Could not launch: " + err.message; }
    btn.disabled = false;
  });
  return form;
}

function feedLine(a, fresh) {
  return el("div", { class: "k-" + a.kind + (fresh ? " new" : "") },
    el("time", { text: clock(a.time) }),
    el("span", {}, a.agent ? el("b", { class: "mono", text: a.agent + " " }) : null, a.text));
}

async function pageSwarm(name, taskId) {
  setNav("swarm:" + name);
  if (!overview) await loadOverview();
  const d = await get("api/swarms/" + encodeURIComponent(name));
  const live = el("span", { class: "live" }, el("span", { class: "dot" }), "connecting");
  const feedBox = el("div", { class: "feed", "aria-live": "polite" }, el("div", { class: "empty", text: "Waiting for activity…" }));
  const members = el("div", { class: "grid" }, d.members.map((m) => {
    const st = m.function ? m.function.state : "down";
    const job = d.spec.lead && d.spec.lead.agent === m.agent ? "lead" : d.spec.verify && d.spec.verify.agent === m.agent ? "verifier" : null;
    return el("div", { class: "card" },
      el("h3", {}, state(st), el("span", { class: "mono", text: m.agent }), job && el("span", { class: "pill", text: job })),
      el("dl", { class: "kv" },
        el("dt", { text: "Roles" }), el("dd", { text: (m.roles || []).join(", ") || "none" }),
        el("dt", { text: "Function" }), el("dd", { text: m.function ? (m.function.detail || st) : "not deployed" }),
        el("dt", { text: "Sessions" }), el("dd", { text: `${m.active} running, ${m.done} done, ${m.failed} failed` }),
        el("dt", { text: "Tokens" }), el("dd", { text: n(m.tokens) }),
        el("dt", { text: "Last seen" }), el("dd", { text: m.lastSeen ? ago(m.lastSeen) : "never" })));
  }));
  const spec = d.spec;
  const tmap = new TaskMap(spec);
  if (taskId) tmap.picked = taskId;
  tmap.update(d.board);
  let adder = null;
  if (overview.addTasks) {
    const box = el("details", { class: "adder" }, el("summary", { class: "btn", text: "Add a task" }));
    const fill = (b) => box.replaceChildren(box.firstChild, addTaskForm({ ...d, board: b }, (id) => { tmap.picked = id; box.open = false; tick(); }));
    fill(d.board);
    box.addEventListener("toggle", () => { if (box.open) get("api/swarms/" + encodeURIComponent(name)).then((x) => fill(x.board)).catch(() => {}); });
    adder = box;
  }
  const refreshRuns = async () => {
    const x = await get("api/swarms/" + encodeURIComponent(name));
    main.querySelector(".runs, .runs-empty")?.replaceWith(runsView(x.runs));
  };
  const onStop = overview.launch ? async (run, btn) => {
    btn.disabled = true;
    try { await send("api/runs/" + encodeURIComponent(run) + "/stop"); await refreshRuns(); }
    catch (err) { btn.disabled = false; btn.title = err.message; }
  } : null;
  const runsView = (runs) => { const t = runsTable(runs, onStop); if (t.tagName !== "TABLE") t.classList.add("runs-empty"); return t; };
  show(
    el("div", { class: "row" }, el("h1", { text: d.name }), live),
    el("p", { class: "sub", text: `${d.members.length} agents sharing board "${spec.board.collection}"` +
      (spec.maxHops ? `, chains stop ${spec.maxHops} agents deep` : "") }),
    teamLine(spec),
    errors(d.errors),
    budget(d.budget),
    el("h2", { text: "Runs" }),
    overview.launch ? launchForm(d, refreshRuns) : el("p", { class: "muted", text: overview.viewer && overview.viewer.canWrite === false
      ? "Only the owner can start and stop runs. You are seeing the public view." : "Launching is off in this console (console.runs.enabled)." }),
    runsView(d.runs),
    el("div", { class: "row maptitle" }, el("h2", { text: "Map" }), adder), tmap.root,
    el("h2", { text: "Members" }), members,
    el("details", { class: "columns" }, el("summary", { text: "Board as columns, with shared notes" }), boardView(d.board)),
    el("div", { class: "split" },
      el("section", {}, el("h2", { text: "Sessions" }), sessionsTable(d.sessions)),
      el("section", {}, el("h2", { text: "Live activity" }), feedBox)));

  feed = new EventSource("api/swarms/" + encodeURIComponent(name) + "/live");
  let first = true;
  feed.onopen = () => { live.className = "live on"; live.lastChild.textContent = "live"; };
  feed.onerror = () => { live.className = "live"; live.lastChild.textContent = "reconnecting"; };
  feed.onmessage = (e) => {
    const a = JSON.parse(e.data);
    if (first) { feedBox.replaceChildren(); first = false; }
    feedBox.prepend(feedLine(a, true));
    while (feedBox.childElementCount > 200) feedBox.lastChild.remove();
    // A board change redraws the map now, not at the next tick, so tiles
    // move as the work does.
    if (a.kind === "board") { clearTimeout(soon); soon = setTimeout(tick, 250); }
  };
  // Counts, sessions and the board refresh every few seconds; the feed is live.
  let soon = null;
  const tick = async () => {
    try {
      const x = await get("api/swarms/" + encodeURIComponent(name));
      tmap.update(x.board);
      main.querySelector(".board").replaceWith(boardView(x.board));
      main.querySelector(".runs, .runs-empty")?.replaceWith(runsView(x.runs));
      main.querySelector(".split table, .split .empty")?.replaceWith(sessionsTable(x.sessions));
      const meter = main.querySelector(".meter")?.parentElement;
      if (meter) meter.replaceWith(budget(x.budget));
    } catch (_) { /* the next tick tries again */ }
  };
  refresh = setInterval(tick, 5000);
}

async function route() {
  if (feed) { feed.close(); feed = null; }
  if (refresh) { clearInterval(refresh); refresh = null; }
  const h = location.hash.replace(/^#\/?/, "");
  try {
    if (h.startsWith("swarms/")) {
      const [name, kind, id] = h.slice(7).split("/").map(decodeURIComponent);
      await pageSwarm(name, kind === "task" ? id : null);
    }
    else if (h === "services") await pageServices();
    else await pageOverview();
  } catch (err) {
    show(el("h1", { text: "Could not load" }), el("p", { class: "errors", text: String(err.message || err) }));
  }
  main.focus();
}

window.addEventListener("hashchange", route);
route();
