// "Needs you" inbox for the overview page, and the form that adds a task to
// a board by hand. Plain DOM like app.js; values set with textContent.
"use strict";

// needsOf lists what in one swarm is waiting on a person, most urgent first.
function needsOf(d) {
  const out = [];
  const link = (id) => "#/swarms/" + encodeURIComponent(d.name) + (id ? "/task/" + encodeURIComponent(id) : "");
  for (const t of d.board || []) {
    const why = attentionOf(t);
    if (!why) continue;
    const fix = t.attention && t.attention.suggestedFix;
    out.push({ kind: "task", rank: 0, title: `${t.topic || t.id} ${needsLine(1)}`, body: why + (fix ? `. Suggested fix: ${fix}` : ""),
      meta: `${d.name} · ${t.attempts ? t.attempts + " tries so far · " : ""}changed ${ago(t.updated)}`, href: link(t.id), action: "Open the task" });
  }
  const b = d.budget;
  if (b && b.limit && b.used / b.limit >= 0.8) {
    const pct = Math.round((100 * b.used) / b.limit);
    out.push({ kind: "budget", rank: pct >= 100 ? 0 : 1, title: pct >= 100 ? `${d.name} is out of tokens` : `${d.name} has used ${pct}% of its tokens`,
      body: `${n(b.used)} of ${n(b.limit)} this ${b.window} window. ${pct >= 100 ? "Its agents are refused until" : "It resets"} ${ago(b.resetsAt)}. Verified work is kept.`,
      meta: "Raise the budget in the env's values (modelgw.swarms) if it should keep going", href: link(), action: "Open the swarm" });
  }
  for (const r of d.runs || []) {
    const st = r.status || {};
    if (st.phase !== "BudgetExhausted" && st.phase !== "Failed") continue;
    out.push({ kind: "run", rank: 2, title: `Run ${r.name} ${st.phase === "Failed" ? "failed" : "ran out of tokens"}`,
      body: st.reason || goalText(r, d.board), meta: `${d.name} · started ${ago(st.startedAt || r.created)}`, href: link(), action: "See what it got done" });
  }
  return out;
}

const needGlyph = { task: "!", budget: "¢", run: "×" };

// tellAgent is a line for the owner to give an agent, with a button that
// copies it.
function tellAgent(tell) {
  const label = "Copy for your agent";
  const b = el("button", { class: "btn", type: "button", text: label });
  b.addEventListener("click", async () => {
    try { await navigator.clipboard.writeText(tell); b.textContent = "Copied. Paste it to your agent."; }
    catch { b.textContent = "Copy failed: select it by hand"; }
    setTimeout(() => { b.textContent = label; }, 2500);
  });
  return el("div", { class: "tell" }, el("code", { text: tell }), b);
}

// inboxView fetches every swarm and lists what needs a person. It shows
// nothing when nothing does, beyond one quiet line.
async function inboxView(o) {
  const box = el("section", { class: "inbox", "aria-live": "polite" });
  const [problems, ...details] = await Promise.all([loadProblems(o).catch(() => []),
    ...o.swarms.map((s) => get("api/swarms/" + encodeURIComponent(s.name)).catch(() => null))]);
  const needs = problems.flatMap((p) => problemNeeds(p, o)).concat(details.filter(Boolean).flatMap(needsOf)).sort((a, b) => a.rank - b.rank);
  // A visitor can't fix anything, so the same list reads as what the
  // owner has waiting, and each card opens the task to look at it.
  const owner = !o.viewer || o.viewer.canWrite !== false;
  if (!needs.length) {
    box.append(el("p", { class: "calm", text: !o.swarms.length ? "" :
      owner ? "Nothing needs you. Every swarm is running inside its budget." : "Nothing is waiting on the owner. Every swarm is running inside its budget." }));
    return box;
  }
  box.append(el("h2", {}, owner ? "Needs you " : "Waiting on the owner ",
    el("span", { class: "muted", text: `${needs.length} · the agents carry on with everything else` })),
    ...needs.slice(0, 12).map((x) => el("div", { class: "need k-" + x.kind },
      el("span", { class: "glyph", "aria-hidden": "true", text: needGlyph[x.kind] }),
      el("div", { class: "body" }, el("b", { text: x.title }), el("div", { text: owner && x.tell ? x.body.replace(x.tell, "").trim() : x.body }),
        owner && x.tell ? tellAgent(x.tell) : null, el("div", { class: "muted", text: x.meta })),
      el("a", { class: "btn", href: x.href, text: owner ? x.action : "Look" }))));
  return box;
}

// addTaskForm posts a task to the swarm's board: what should be true, the
// role that does it, its area on the map, the goal it belongs to, what it
// waits for and the test that proves it.
function addTaskForm(d, onDone) {
  const tasks = (d.board || []).filter((t) => t.status !== "note");
  const goals = tasks.filter(isGoal);
  const work = tasks.filter((t) => !isGoal(t));
  const roles = (d.spec.roles || []).map((r) => r.name).filter((r) => r !== "lead");
  const areas = [...new Set(work.map((t) => t.brief && t.brief.area).filter(Boolean))];
  const topic = el("input", { id: "t-topic", required: true, maxlength: 2000, placeholder: "Queries on map fields match Firestore" });
  const role = el("select", { id: "t-role" }, roles.map((r) => el("option", { value: r, text: r })));
  const area = el("input", { id: "t-area", maxlength: 80, list: "t-areas", placeholder: "Filters" });
  const list = el("datalist", { id: "t-areas" }, areas.map((a) => el("option", { value: a })));
  const goal = el("select", { id: "t-goal" }, el("option", { value: "", text: "No goal" }),
    goals.map((g, i) => el("option", { value: g.id, text: g.topic || g.id, selected: i === 0 ? "selected" : null })));
  const deps = el("select", { id: "t-deps", multiple: true, size: Math.min(6, Math.max(2, work.length)) },
    work.map((t) => el("option", { value: t.id, text: t.topic || t.id })));
  const check = el("input", { id: "t-check", maxlength: 2000, class: "mono", placeholder: "go test ./internal/dataapi -run TestQuery/map_fields" });
  const msg = el("span", { class: "muted", role: "status" });
  const btn = el("button", { class: "btn", type: "submit", text: "Add to the board" });
  const form = el("form", { class: "launch card addtask" },
    el("div", {}, el("label", { for: "t-topic", text: "What should be true when it's done" }), topic),
    el("div", { class: "launch-row" },
      el("div", {}, el("label", { for: "t-role", text: "Done by role" }), role),
      el("div", {}, el("label", { for: "t-area", text: "Area on the map" }), area, list),
      el("div", {}, el("label", { for: "t-goal", text: "Part of" }), goal)),
    el("div", { class: "launch-row two" },
      el("div", {}, el("label", { for: "t-deps", text: "Waits for (pick any)" }), deps),
      el("div", {}, el("label", { for: "t-check", text: "Test that proves it" }), check,
        el("div", { class: "muted", text: "Workers and the verifier get it in the brief. Leave it empty if you don't have one yet." }))),
    el("div", { class: "row" }, btn, msg));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    btn.disabled = true; msg.textContent = "Adding…";
    try {
      const r = await send("api/swarms/" + encodeURIComponent(d.name) + "/tasks", {
        topic: topic.value, role: role.value, area: area.value, parent: goal.value,
        dependsOn: [...deps.selectedOptions].map((o) => o.value), check: check.value });
      msg.textContent = `Added ${r.id}. It shows on the map now; a ${role.value} member picks it up when it's free.`;
      topic.value = ""; check.value = "";
      onDone(r.id);
    } catch (err) { msg.textContent = "Could not add it: " + err.message; }
    btn.disabled = false;
  });
  return form;
}
