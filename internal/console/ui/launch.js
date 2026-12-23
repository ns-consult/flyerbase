// "Start a swarm": the launch form on a swarm page, in three steps. The
// goal and what proves it done; what the swarm will do with it, from the
// Swarm's own limits; and the token cap, with the odds that it is enough
// from this swarm's finished runs. Plain DOM like app.js; values from the
// API are set with textContent.
"use strict";

const launchDefaults = { maxTasks: 20, maxRounds: 3, maxStalls: 3, maxAttempts: 3 };

// pastRuns is what the swarm's finished runs spent: succeeded runs give the
// odds, runs that ran out of tokens say which caps were too small.
function pastRuns(runs) {
  const ok = (runs || []).filter((r) => r.status && r.status.phase === "Succeeded" && r.status.tokens > 0)
    .map((r) => r.status.tokens).sort((a, b) => a - b);
  const short = (runs || []).filter((r) => r.status && r.status.phase === "BudgetExhausted" && r.spec.budget && r.spec.budget.tokens)
    .map((r) => r.spec.budget.tokens);
  return { ok, short };
}

// quantile of a sorted list, nearest rank.
function quantile(sorted, q) {
  if (!sorted.length) return 0;
  return sorted[Math.min(sorted.length - 1, Math.max(0, Math.ceil(q * sorted.length) - 1))];
}

// roundUp to a number a person would type.
function roundUp(v) {
  const step = v >= 100000 ? 10000 : v >= 10000 ? 1000 : 100;
  return Math.ceil(v / step) * step;
}

// budgetOdds says how likely a cap is to be enough, and what to pick
// instead. cap 0 means no cap of its own.
function budgetOdds(d, cap) {
  const { ok, short } = pastRuns(d.runs);
  const out = { level: "info", lines: [], suggest: 0 };
  if (ok.length >= 3) {
    out.suggest = roundUp(quantile(ok, 0.8));
    const typical = quantile(ok, 0.5);
    if (cap > 0) {
      const within = ok.filter((t) => t <= cap).length;
      const pct = Math.round((100 * within) / ok.length);
      out.level = pct >= 80 ? "good" : pct >= 50 ? "warn" : "bad";
      out.lines.push(`${within} of ${ok.length} finished runs here spent ${n(cap)} or less (${pct}%). A typical run spends ${n(typical)}.`);
    } else {
      out.lines.push(`A typical run here spends ${n(typical)}; 8 in 10 finish within ${n(out.suggest)}.`);
    }
  } else if (ok.length) {
    out.lines.push(`Only ${ok.length} finished run${ok.length > 1 ? "s" : ""} to go by: ${ok.map(n).join(", ")} tokens. Odds firm up after three.`);
    out.suggest = roundUp(Math.max(...ok) * 1.5);
  } else {
    out.lines.push("No finished runs here yet, so there are no odds. The first run sets the baseline.");
  }
  const tooSmall = short.filter((c) => cap > 0 && c >= cap);
  if (tooSmall.length) {
    out.level = "bad";
    out.lines.push(`${tooSmall.length} earlier run${tooSmall.length > 1 ? "s" : ""} ran out of tokens with a cap this size or bigger.`);
  }
  const spec = d.spec, b = spec.budget || {};
  if (b.taskTokens && spec.lead) {
    const most = (spec.lead.maxTasks || launchDefaults.maxTasks) * b.taskTokens * ((spec.verify && spec.verify.maxAttempts) || launchDefaults.maxAttempts);
    out.lines.push(`Worst case: ${spec.lead.maxTasks || launchDefaults.maxTasks} tasks × ${n(b.taskTokens)} tokens a try × ${(spec.verify && spec.verify.maxAttempts) || launchDefaults.maxAttempts} tries = ${n(most)}.`);
  }
  const w = d.budget;
  if (w && w.limit) {
    const left = Math.max(0, w.limit - w.used);
    if (!cap || cap > left) {
      if (out.level !== "bad") out.level = "warn";
      out.lines.push(`The swarm has ${n(left)} left this ${w.window} window (resets ${ago(w.resetsAt)}); the run pauses if that runs out first.`);
    }
  }
  return out;
}

// doneHint grades the "done when": a check the verifier can run beats a
// sentence, and an empty one leaves the call to the lead.
function doneHint(text, who) {
  const t = text.trim();
  if (!t) return { level: "warn", text: `Without this ${who} decides when the goal is met. Name a test or a command if you can.` };
  if (/\bTest[A-Z]\w*|go test|npm (run )?test|pytest|make \w+|`[^`]+`|passes|exit 0/i.test(t))
    return { level: "good", text: "Good: the verifier can run that to decide." };
  if (t.length < 12) return { level: "warn", text: "Short. Say what someone could check to know it's done." };
  return { level: "info", text: "Fine. A test name or a command makes it checkable, not a judgment call." };
}

// launchSteps is what will happen to the goal, from the Swarm's limits.
function launchSteps(d, role) {
  const spec = d.spec, steps = [];
  const workers = (spec.members || []).filter((m) => !(spec.lead && m.agent === spec.lead.agent) && !(spec.verify && m.agent === spec.verify.agent));
  const names = (list) => list.length > 3 ? `${list.slice(0, 3).join(", ")} and ${list.length - 3} more` : list.join(", ");
  if (spec.lead) {
    const l = spec.lead;
    steps.push({ who: l.agent, kind: "lead", text: `plans the goal into at most ${l.maxTasks || launchDefaults.maxTasks} tasks, with what each waits for and the test that proves it. It may replan up to ${l.maxRounds || launchDefaults.maxRounds} times.` });
    steps.push({ who: names(workers.map((m) => m.agent)) || "the members", kind: "work", text: "claim tasks as they open and hand in their work." });
  } else {
    const takers = workers.filter((m) => (m.roles || []).includes(role)).map((m) => m.agent);
    steps.push({ who: names(takers) || "nobody yet", kind: "work", text: takers.length ? `takes the goal as one ${role} task.` : `takes ${role} work: add a member with that role first.` });
  }
  if (spec.verify) {
    const v = spec.verify;
    steps.push({ who: v.agent, kind: "check", text: `checks each ${v.per || "goal"}. Rejected work goes back with the findings, up to ${v.maxAttempts || launchDefaults.maxAttempts} tries.` +
      (v.required ? " Only verified work counts." : "") });
  }
  steps.push({ who: "", kind: "stop", text: `It stops when the goal is done, the cap runs out, or you stop it.` +
    (spec.lead ? ` After ${spec.lead.maxStalls || launchDefaults.maxStalls} setbacks in a row it pauses and the lead replans.` : "") });
  return steps;
}

function launchForm(d, onDone) {
  const goal = el("textarea", { id: "goal", rows: 2, required: true, maxlength: 4000, placeholder: "Check this week's flyers for double-booked venues" });
  const done = el("input", { id: "done", maxlength: 2000, placeholder: "TestOverlap passes for every flyer" });
  const role = el("select", { id: "role" }, (d.spec.roles || []).filter((r) => r.name !== "lead").map((r) => el("option", { value: r.name, text: r.name })));
  const tokens = el("input", { id: "tokens", type: "number", min: 0, step: 1000, placeholder: "no cap" });
  const msg = el("span", { class: "muted", role: "status" });
  const btn = el("button", { class: "btn", type: "submit", text: "Start" });
  const hint = el("p", { class: "hint" });
  const steps = el("ol", { class: "steps" });
  const odds = el("div", { class: "odds" });
  const use = el("button", { class: "btn small ghost", type: "button" });
  use.addEventListener("click", () => { tokens.value = use.dataset.v; redraw(); });

  const redraw = () => {
    const h = doneHint(done.value, d.spec.lead ? "the lead" : "whoever takes it");
    hint.className = "hint l-" + h.level; hint.textContent = h.text;
    const cap = Number(tokens.value || 0);
    const o = budgetOdds(d, cap);
    odds.className = "odds l-" + o.level;
    odds.replaceChildren(...o.lines.map((t) => el("div", { text: t })));
    if (o.suggest && o.suggest !== cap) {
      use.dataset.v = String(o.suggest); use.textContent = `Use ${n(o.suggest)}`; odds.append(use);
    }
  };
  // The steps animate in, so they redraw only when the role changes, not
  // on every key.
  const drawSteps = () => steps.replaceChildren(...launchSteps(d, role.value).map((s) =>
    el("li", { class: "k-" + s.kind }, s.who ? el("b", { class: "mono", text: s.who + " " }) : null, s.text)));
  for (const x of [done, tokens]) x.addEventListener("input", redraw);
  role.addEventListener("change", () => { drawSteps(); redraw(); });

  const form = el("form", { class: "launch card start" },
    el("div", { class: "step" }, el("span", { class: "num", text: "1" }), el("div", {},
      el("label", { for: "goal", text: "Goal" }), goal,
      el("label", { for: "done", text: "Done when" }), done, hint,
      d.spec.lead ? null : el("div", {}, el("label", { for: "role", text: "Goes to role" }), role))),
    el("div", { class: "step" }, el("span", { class: "num", text: "2" }), el("div", {},
      el("label", { text: "What happens" }), steps)),
    el("div", { class: "step" }, el("span", { class: "num", text: "3" }), el("div", {},
      el("label", { for: "tokens", text: "Token cap for this run" }), tokens, odds)),
    el("div", { class: "row" }, btn, msg));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    btn.disabled = true; msg.textContent = "Starting…";
    try {
      const r = await send("api/swarms/" + encodeURIComponent(d.name) + "/runs",
        { goal: goal.value, doneWhen: done.value, role: d.spec.lead ? "" : role.value, tokens: Number(tokens.value || 0) });
      msg.textContent = `Started ${r.name}. The goal is on the board in a few seconds; watch the map below.`;
      goal.value = ""; done.value = "";
      redraw();
      onDone();
    } catch (err) { msg.textContent = "Could not start: " + err.message; }
    btn.disabled = false;
  });
  drawSteps();
  redraw();
  return form;
}
