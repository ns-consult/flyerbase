// The owner's yes to a release, on the release page: pick changes, approve them
// at once, and take that back until a release has them (docs/problems.md,
// "Approving a release"). Uses ../shared/common.js, and got, problem, titleOf,
// objected, load and render from release.js.
"use strict";

// What is picked: a change's view as it was then, by its hand-in. A yes is for
// what the reader saw, so a change that has something new to see since is
// dropped, and news names it.
const pickedViews = new Map();
let approving = { busy: false, error: "", done: "", news: "" };

function resetApproving() { pickedViews.clear(); approving = { busy: false, error: "", done: "", news: "" }; }

const canPick = (c) => !!got.canApprove && tools.has("desk_approve") && !c.approved && !c.hold;
const byTask = (task) => got.changes.find((c) => c.task === task);

// withNeeds is a change and all that it doesn't merge without, of those that
// aren't approved yet.
function withNeeds(c, out = new Set()) {
  if (!c || out.has(c) || c.approved) return out;
  out.add(c);
  for (const t of c.needs || []) withNeeds(byTask(t), out);
  return out;
}

function pickChange(c) { for (const x of withNeeds(c)) pickedViews.set(x.handin, x.view); }

// unpickChange leaves a change out, and with it those that need it.
function unpickChange(c) {
  for (const x of got.changes) if (withNeeds(x).has(c)) pickedViews.delete(x.handin);
}

// checkPicks drops what can't be approved any more as it was picked.
function checkPicks() {
  const news = [];
  for (const [handin, view] of [...pickedViews]) {
    const c = got.changes.find((x) => x.handin === handin);
    if (c && canPick(c) && c.view === view) continue;
    if (c && canPick(c)) { news.push(c); unpickChange(c); }
    pickedViews.delete(handin);
  }
  if (news.length) approving.news = `Something new came in on ${news.map((c) => `"${c.title || c.task}"`).join(" and ")}, so look again before you pick ${news.length === 1 ? "it" : "them"}.`;
}

async function sayApprove(list, takeBack) {
  approving = { busy: true, error: "", done: "", news: "" }; render();
  try {
    const r = await call("desk_approve", { problem, changes: list, ...(takeBack ? { takeBack: true } : {}) });
    const named = new Set(list.map((x) => x.handin)), n = list.length;
    const stuck = (r.changes || []).filter((x) => !named.has(x.handin) && (x.waits || []).length);
    approving.done = takeBack ? "Your approval is taken back." + (stuck.length ? ` ${stuck.map((x) => `"${titleOf(x.task)}"`).join(" and ")} can't go out without it, so ${stuck.length === 1 ? "that waits" : "those wait"} as well.` : "")
      : `${n === 1 ? "One change is" : n + " changes are"} approved. ${n === 1 ? "It goes" : "They go"} to the main branch without you, once the repository's own checks pass.`;
    if (!takeBack) pickedViews.clear();
  } catch (e) { approving.error = e.message; }
  await load();
  if (approving.error && approving.news) { approving.news = "Nothing was approved. " + approving.news; approving.error = ""; } // the same, with the change's title
  approving.busy = false; render();
}

// pickBox is a card's tick.
function pickBox(c) {
  if (!canPick(c)) return null;
  const on = pickedViews.has(c.handin);
  return el("button", { class: "tick", type: "button", "data-keep": "pick-" + c.handin, "aria-pressed": on ? "true" : "false", disabled: approving.busy, "aria-label": (on ? "Leave out " : "Pick ") + (c.title || c.task), text: on ? "✓" : "",
    onclick: () => { approving.news = approving.done = approving.error = ""; if (on) unpickChange(c); else pickChange(c); render(); } });
}

// takenBackBox says that the main branch had a change in a release that was
// taken back as a whole. It is the first thing to know before approving again.
function takenBackBox(c) {
  const b = c.takenBack;
  if (!b) return null;
  if (ownReleases()) return el("div", { class: "banner info", text: `It was online, until an earlier release was put back ${ago(b.at)}.` });
  return el("div", { class: "banner warn" },
    el("div", {}, el("b", { text: `The main branch had this change, and a commit there took it back ${ago(b.at)}. ` }),
      "It went out together with others, and all of them were taken back, so the fault may be in another one."),
    b.reason ? el("div", { class: "said", text: b.reason }) : null,
    el("div", { class: "muted" }, "Commit ", el("span", { class: "mono", text: String(b.commit || "").slice(0, 12) }), ". If you know which change is at fault, turn that one down on the map and approve the others."));
}

// approvedBox says that a change is approved, and what still keeps it.
function approvedBox(c) {
  const a = c.approved, waits = c.waits || [];
  if (!a) return null;
  return el("div", { class: "banner " + (c.held || waits.length ? "info" : "ok") },
    el("div", {}, el("b", { text: `${begin(personName(a.by))} approved it ${ago(a.at)}. ` }),
      c.held ? "It can't go out yet." : waits.length ? `It waits for ${waits.map((t) => `"${titleOf(t)}"`).join(" and ")}, and can't go out without ${waits.length === 1 ? "it" : "them"}.` : "It goes to the main branch by itself, which can take an hour or so."),
    c.held ? el("div", { class: "said", text: c.held }) : null,
    got.canApprove && tools.has("desk_approve") ? el("div", {}, el("button", { class: "btn", type: "button", disabled: approving.busy, text: "Take the approval back", onclick: () => sayApprove([{ handin: c.handin }], true) })) : null);
}

// approveBar stays at the bottom of the window while there is something to
// approve.
function approveBar() {
  const open = got.changes.filter(canPick), msg = approving.done ? el("div", { class: "banner ok", role: "status", text: approving.done }) : null;
  const wrong = approving.error ? el("div", { class: "banner err", role: "alert", text: approving.error }) : null;
  const news = approving.news ? el("div", { class: "banner info", role: "status", text: approving.news }) : null;
  if (!open.length) return msg || wrong || news ? el("div", {}, wrong, news, msg) : null;
  const n = pickedViews.size, faulty = open.filter((c) => pickedViews.has(c.handin) && proven(c.readings).length), clear = open.filter((c) => ![...withNeeds(c)].some((x) => objected(x) || x.takenBack || touches(x))), left = clear.filter((c) => !pickedViews.has(c.handin)).length;
  return el("section", { class: "card approvebar", "aria-label": "Approve a release" }, wrong, news, msg,
    faulty.length ? el("div", { class: "banner err" }, el("b", { text: `Picked with a proven fault: ${faulty.map((c) => `"${c.title || c.task}"`).join(" and ")}.` })) : null,
    el("div", { class: "chips" },
      el("button", { class: "btn pri", type: "button", disabled: !n || approving.busy, text: approving.busy ? "Sending…" : n ? `Approve ${n === 1 ? "one change" : n + " changes"}` : "Pick changes to approve",
        onclick: () => sayApprove([...pickedViews].map(([handin, view]) => ({ handin, view }))) }),
      left ? el("button", { class: "btn", type: "button", disabled: approving.busy, text: clear.length === open.length ? `Pick all ${open.length}` : `Pick the ${clear.length === 1 ? "one" : clear.length} that ${clear.length === 1 ? "needs" : "need"} no closer look`, onclick: () => { approving.done = approving.news = ""; clear.forEach(pickChange); render(); } }) : null,
      n ? el("button", { class: "btn", type: "button", disabled: approving.busy, text: "Pick none", onclick: () => { pickedViews.clear(); render(); } }) : null),
    el("span", { class: "muted", text: "What you approve goes to the main branch by itself, once the repository's own checks pass with exactly that. Until then you can take it back. A change brings along those that it can't go without." }));
}
