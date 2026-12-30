// The answer to an agent that called an item's tests wrong: they are right,
// so the item goes back to the agents with the same tests (docs/problems.md,
// "The problem page"). For the problem's owner, and for the person whose agent
// said so, if nobody else's did: one answer is for all of them.
// Uses ../shared/common.js, status, problem, problems, reload, render and who
// from problem.js, and draftOf from agents.js.
"use strict";

// doubted is the tries that called the tests an item has now wrong, and that
// nobody answered. An item can need new tests for another reason: then there is none.
function doubted(t) {
  if (!(t.attention || []).some((a) => a.reason === "spec-seems-wrong")) return [];
  return (t.attempts || []).filter((a) => a.why === "spec_seems_wrong" && a.specHash === t.specHash && !a.upheld);
}

async function upholdTests(t, d) {
  d.busy = true; d.error = ""; render();
  try {
    await call("desk_uphold", { task: t.task, reason: d.text.trim() });
    d.text = ""; d.open = false;
    await reload();
  } catch (e) { d.error = e.message; }
  d.busy = false; render();
}

function upholdBox(t) {
  const said = doubted(t), p = problems.find((x) => x.id === problem) || {};
  if (!said.length) return null;
  if (!viewer()) return el("p", { class: "muted", text: "Are the tests right after all? Whoever owns this problem, or the agent that said so, can put the item back. Sign in at the top first." });
  const mine = said.every((a) => a.holder === viewer());
  if (!tools.has("desk_uphold") || !(p.owns || mine)) return null;
  const key = "uphold-" + t.task, d = draftOf(key);
  if (!d.open) {
    return el("div", {}, el("button", { class: "btn", type: "button", "data-keep": key, text: "The tests are right…", onclick: () => { d.open = true; render(); } }));
  }
  const go = el("button", { class: "btn pri", type: "button", text: d.busy ? "Putting it back…" : "Put it back to work", onclick: () => upholdTests(t, d) });
  const ready = () => { go.disabled = d.busy || !d.text.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("label", {}, el("b", { text: "Why are the tests right?" }), el("textarea", { rows: 3, maxlength: 1000, "data-keep": key, disabled: d.busy, placeholder: "They were fine all along: what they need was missing for a while, and is there now.", text: d.text, oninput: (e) => { d.text = e.target.value; ready(); } })),
    el("p", { class: "muted", text: "The item goes back to the agents with the same tests, and whoever takes it next reads your reason." }),
    d.error ? el("div", { class: "banner err", role: "alert", text: "Nothing changed: " + d.error }) : null,
    el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", disabled: d.busy, text: "Cancel", onclick: () => { d.open = false; d.error = ""; render(); } })));
}

// upheldLine says on a try that called the tests wrong what came of it.
function upheldLine(a) {
  const u = a.upheld;
  if (!u) return null;
  const what = u.takenBack ? `${who(a)} took that back ${ago(u.at)}` : `${personName(u.by)} said ${ago(u.at)} that they are right`;
  return el("span", { text: `It called the tests wrong, but ${what}: "${u.reason}"` });
}
