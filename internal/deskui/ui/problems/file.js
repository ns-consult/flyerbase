// The problem's file against the desk: when problem.yaml on the repository's
// default branch says something else than the desk has, its owner sees what
// would change and applies it with one button (docs/problems.md, "Opening a
// problem"). It is flyerbase desk open, without a terminal.
// Uses ../shared/common.js, and status, problem, problems, render and reload
// from problem.js.
"use strict";

// What the file would change: {text, changed, url, busy, error}, or null.
let fileNews = null, fileDone = "", fileAsked = "";

// repoFile is where a public GitHub repository serves a problem's file, and
// where a person reads it.
function repoFile(p) {
  const m = /^https:\/\/github\.com\/([\w.-]+)\/([\w.-]+?)(?:\.git)?\/?$/.exec((p && p.repository) || "");
  const path = `${m && m[1]}/${m && m[2]}`, file = `problems/${encodeURIComponent((p && p.id) || "")}/problem.yaml`;
  return m ? { raw: `https://raw.githubusercontent.com/${path}/HEAD/${file}`, page: `https://github.com/${path}/blob/HEAD/${file}` } : null;
}

// checkFile asks the desk once per problem and sign-in what the file would
// change. Whoever may not change the problem is told nothing: the desk
// refuses them, and the offer isn't for them.
async function checkFile() {
  const p = problems.find((x) => x.id === problem), at = repoFile(p), key = problem + "\n" + viewer();
  if (key === fileAsked) return;
  fileAsked = key; fileNews = null; fileDone = "";
  if (!at || !p.works || !tools.has("desk_open")) return;
  try {
    const res = await fetch(at.raw, { credentials: "omit", cache: "no-cache" });
    if (!res.ok) return;
    const text = await res.text(), r = await call("desk_open", { file: text, check: true });
    // A file that names another problem isn't this one's.
    if (key !== fileAsked || r.problem !== problem || r.new || !(r.changed || []).length) return;
    fileNews = { text, changed: r.changed, url: at.page, busy: false, error: "" };
    render();
  } catch { /* not its owner, or no such file: nothing to offer */ }
}

// valueIn reads a one-line value of the file's spec, or "" when the file
// doesn't have it on one line.
function valueIn(text, field) {
  const m = new RegExp(`^  ${field}:[ \\t]+([^#\\n]*[^#\\s])`, "m").exec(text);
  return m && !/^[>|]/.test(m[1]) ? m[1].replace(/^(["'])(.*)\1$/, "$2") : "";
}

const hasField = (text, field) => new RegExp(`^  ${field}:`, "m").test(text);

// changeText says in words what a changed field means.
function changeText(text, field, changed) {
  const v = valueIn(text, field), n = Number(v), gone = !hasField(text, field), num = !gone && n > 0;
  switch (field) {
    case "lockAfterAttacks": case "closeGaps": return lockChange(text);
    case "branch": return gone ? "What passes no longer collects on a branch of its own: a person merges each pull request." : v ? `What passes collects on the branch ${v} by itself, and goes to the main branch in releases.` : "The branch for finished work changes.";
    case "budget": case "budgetPer": case "budgetCounts": return budgetChange(text, changed);
    case "holdMembers": return v === "true" ? "What members make waits for your look before it goes on the branch for finished work. They write no tests meanwhile. What is on the branch already stays there."
      : "What members make goes on the branch for finished work by itself, without your look, and they can write tests.";
    case "maxAttempts": return num ? `A task needs a person after ${n} failed tr${n === 1 ? "y" : "ies"}.` : "The number of tries for a task changes.";
    case "maxLeases": return num ? `One person can hold ${n} task${n === 1 ? "" : "s"} at once.` : "The number of tasks one person holds at once changes.";
    case "visibility": return v === "public" ? "The problem becomes public: anyone can read it, signed in or not." : "Only the problem's members can read it.";
    case "title": return v ? `The title becomes "${v}".` : "The title changes.";
    case "houseAgents": return v ? `The house agents become ${v.replace(/^\[|\]$/g, "") || "none"}.` : "The house agents change.";
    case "epics": return gone ? "The items are no longer grouped under epics." : "The epics that the items are grouped under change. The items themselves stay as they are.";
    case "description": return "The description changes.";
    default: return `${field} changes.`;
  }
}

// lockChange says in one line when the rules lock tests, whichever of the two settings
// for that changes.
function lockChange(text) {
  const n = Number(valueIn(text, "lockAfterAttacks"));
  if (!hasField(text, "lockAfterAttacks")) return "People lock the tests again. The rules no longer do.";
  if (!(n > 0)) return "The rules for locking tests change.";
  const then = valueIn(text, "closeGaps") === "true" ? "the version that follows, which nobody attacks" : "whatever still does";
  return `Nobody has to lock tests any more. The problem's rules lock them once an attack finds nothing that gets past them, or after ${n} attacked version${n === 1 ? "" : "s"} at most, ${then}.`;
}

// budgetChange says the budget, how often it renews and whose tokens count in one line,
// whichever of them changes.
function budgetChange(text, changed) {
  const owner = valueIn(text, "budgetCounts") === "owner";
  const whose = !changed.includes("budgetCounts") ? "" : owner ? "Only what your own agents and the house agents take counts against the token budget. What members spend still shows, but stops nobody."
    : "What everybody's agents take counts against the token budget.";
  return [changed.some((c) => c === "budget" || c === "budgetPer") ? budgetSize(text) : "", hasField(text, "budget") ? whose : ""].filter(Boolean).join(" ") || "Whose tokens count against a budget changes.";
}

function budgetSize(text) {
  const n = Number(valueIn(text, "budget")), per = valueIn(text, "budgetPer");
  if (!hasField(text, "budget")) return "The token budget is lifted: there is no limit.";
  if (!(n > 0) || per && !budgetSpans[per]) return "The token budget changes.";
  return per ? `The token budget becomes ${tok(n)} for the work in any ${spanText(per)}, so it renews by itself.` : `The token budget becomes ${tok(n)}, for all the work on it.`;
}

// Fields that share one line, by what the line is about.
const oneLine = { budget: "budget", budgetPer: "budget", budgetCounts: "budget", lockAfterAttacks: "locks", closeGaps: "locks" };

function fileBox() {
  if (fileAsked !== problem + "\n" + viewer()) return null;
  if (fileDone) return el("div", { class: "banner ok", role: "status", text: fileDone });
  const f = fileNews;
  if (!f) return null;
  const go = async () => {
    f.busy = true; f.error = ""; render();
    try {
      // The very text the desk was asked about, so that what was read is
      // what happens.
      await call("desk_open", { file: f.text });
      fileNews = null; fileDone = "Done. The desk now has the problem as its file says.";
      await reload();
    } catch (e) { f.error = "Nothing changed: " + e.message; f.busy = false; }
    render();
  };
  return el("section", { class: "card filenews" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "The problem's file has changed" }), el("span", { class: "muted", text: "only you, its owner, see this" })),
      el("button", { class: "btn pri", type: "button", disabled: f.busy, text: f.busy ? "Applying…" : "Apply the changes", onclick: go })),
    el("ul", {}, f.changed.filter((c, i) => !oneLine[c] || f.changed.findIndex((x) => oneLine[x] === oneLine[c]) === i).map((c) => el("li", { text: changeText(f.text, c, f.changed) }))),
    f.error ? el("div", { class: "banner err", role: "alert", text: f.error }) : null,
    el("span", { class: "muted" }, "From ", safeLink(f.url, "problem.yaml"), ". Its members and lockers stay as they are."));
}
