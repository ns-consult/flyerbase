// The owner's look at members' changes before those go on the problem's branch, on the
// release page (docs/problems.md, "Looking at members' changes first"). One at a time,
// since it is somebody's code that other people's agents will run. Uses
// ../shared/common.js, and got, problem, titleOf, changeCard, objected, load and render
// from release.js.
"use strict";

// The change that the owner is about to let on or to turn down: {handin, view, no,
// reason, busy, error}, and what came of the last one. A yes is for what they saw, so
// one that has something new to see since is asked about again.
let deciding = null, decided = null; // decided: {text, pull} or {news}
let wentTo = ""; // the change that the address named, once the page went there

const branchName = () => got.branch || "the branch for finished work";
const mayAdmit = () => !!got.canAdmit && tools.has("desk_admit");
function resetAdmit() { deciding = decided = null; }

// checkDeciding drops a question about a change that isn't as it was.
function checkDeciding() {
  const d = deciding, c = d && (got.waiting || []).find((x) => x.handin === d.handin);
  if (!d || d.busy || c && (d.no || c.view === d.view)) return;
  deciding = null;
  decided = { news: c ? `Something new came in on "${c.title || c.task}", so look again before you let it on.` : "That change doesn't wait any more." };
}

// filesOf is the page with a pull request's files, or the pull request itself elsewhere.
const filesOf = (pull) => /^https:\/\/github\.com\/[^/]+\/[^/]+\/pull\/\d+$/.test(pull || "") ? pull + "/files" : pull;

async function sayAdmit(c) {
  const d = deciding;
  d.busy = true; d.error = ""; render();
  try {
    if (d.no) await call("desk_reject", { problem, handin: d.handin, reason: d.reason.trim() });
    else await call("desk_admit", { problem, changes: [{ handin: d.handin, view: d.view }] });
    decided = d.no ? { text: `"${c.title || c.task}" is turned down. Whoever takes the task next reads why.`, pull: c.pull }
      : { text: `"${c.title || c.task}" goes on ${branchName()} by itself now. It still needs your approval to get to the main branch.` };
    deciding = null;
    await load();
  } catch (e) { d.error = e.message; d.busy = false; await load(); }
  render();
  // The card is gone then, so the page goes to what came of it.
  const said = decided && document.getElementById("decided");
  if (said) said.scrollIntoView({ block: "center" });
}

// holdLine says whose work a change is.
function holdLine(c) {
  const h = c.hold, who = (h.writers || []).map(personName);
  return [h.fault ? `${begin(agentName(h.fault.agent))} read it and proved that it lets something through that should be refused: ${faultIn(h.fault.says)}` : "", h.maker ? `${begin(personName(h.maker))}, a member, made this change.` : "", who.length ? `It brings tests that ${who.join(" and ")} wrote.` : ""].filter(Boolean).join(" ");
}

// admitBox is what the owner does about a change that waits for them.
function admitBox(c) {
  const d = deciding && deciding.handin === c.handin ? deciding : null, busy = !!(deciding && deciding.busy);
  const files = changeLink(filesOf(c.pull), "Read its files", "look");
  if (files.tagName === "A") files.className = "btn";
  const ask = (no) => { deciding = { handin: c.handin, view: c.view, no, reason: "", busy: false, error: "" }; decided = null; render(); };
  const cancel = el("button", { class: "btn", type: "button", disabled: busy, text: "Cancel", onclick: () => { deciding = null; render(); } });
  const failed = d && d.error ? el("div", { class: "banner err", role: "alert", text: d.error }) : null;
  if (!mayAdmit()) return el("p", { class: "muted", text: "The problem's owner looks at it, and lets it on or turns it down." });
  if (!d) {
    return el("div", { class: "chips" }, files, el("button", { class: "btn pri", type: "button", disabled: busy, "data-keep": "admit-" + c.handin, text: `Let it on ${branchName()}…`, onclick: () => ask(false) }),
      el("button", { class: "btn", type: "button", disabled: busy, text: "Turn it down…", onclick: () => ask(true) }));
  }
  if (!d.no && c.hold.fault && !c.hold.maker) {
    return el("div", { class: "refuse" },
      el("p", {}, el("b", { text: "Let it on in spite of the fault? " }), `An agent's test shows that it lets something through that should be refused. Everybody's agents then start from ${branchName()} with it, and the next release can bring it.`),
      failed,
      el("div", { class: "chips" }, files, el("button", { class: "btn bad", type: "button", disabled: d.busy, "data-keep": "admit-yes", text: d.busy ? "Letting it on…" : "Yes, let it on with this fault", onclick: () => sayAdmit(c) }), cancel));
  }
  if (!d.no) {
    return el("div", { class: "refuse" },
      el("p", {}, el("b", { text: "Have you read its files? " }), `Everybody's agents start from ${branchName()} and run what is there on their people's machines. The checks say that it passes its tests, not that it does nothing else.` + (objected(c) ? " An agent that read it objects." : "")),
      el("p", { class: "muted", text: "You can still turn it down later, until a release has it." }), failed,
      el("div", { class: "chips" }, files, el("button", { class: "btn pri", type: "button", disabled: d.busy, "data-keep": "admit-yes", text: d.busy ? "Letting it on…" : `Yes, let it on ${branchName()}`, onclick: () => sayAdmit(c) }), cancel));
  }
  const go = el("button", { class: "btn bad", type: "button", text: d.busy ? "Turning it down…" : "Turn it down for good", onclick: () => sayAdmit(c) });
  const ready = () => { go.disabled = d.busy || !d.reason.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("label", {}, el("b", { text: "What is wrong with it?" }), el("textarea", { rows: 3, maxlength: 1000, "data-keep": "admit-no", disabled: d.busy, text: d.reason, oninput: (e) => { d.reason = e.target.value; ready(); } })),
    el("p", { class: "muted", text: "Whoever takes the task next reads this. It can't be taken back." }), failed,
    el("div", { class: "chips" }, go, cancel));
}

// waitingPart is the changes that wait for the owner's look, before everything that a
// release would bring.
function waitingPart() {
  const list = got.waiting || [], n = list.length;
  const said = decided && el("div", { class: "banner " + (decided.news ? "info" : "ok"), role: "status", id: "decided" }, decided.news || decided.text, stillOpen(decided.pull));
  if (!n) return said ? [said] : [];
  return [el("section", { class: "waitinghead" }, el("h2", { text: got.canAdmit ? `Look at ${n === 1 ? "this one" : `these ${n}`} before ${n === 1 ? "it goes" : "they go"} on ${branchName()}` : `${n === 1 ? "One change waits" : n + " changes wait"} for the owner's look` }),
    el("p", { class: "muted", text: (list.some((c) => !c.hold.fault || c.hold.maker) ? `Members' changes passed every check. Nobody's agent gets them from ${branchName()} before the owner says yes. ` : "") +
      (list.some((c) => c.hold.fault) ? "A change with a proven fault that lets something through waits until a second agent judges it, or the owner decides." : "") })),
    said, ...list.map(changeCard), got.changes.length ? el("h2", { text: "What a release would bring now" }) : null];
}

// goToAsked takes the reader to the change that the address names, once.
function goToAsked() {
  const id = decodeURIComponent(location.hash.slice(1));
  if (!/^(look|change)-/.test(id) || id === wentTo) return;
  const card = document.getElementById(id);
  if (card) { wentTo = id; card.scrollIntoView({ block: "start" }); }
}
