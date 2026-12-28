// Taking a task off the board, and putting it back: for the problem's owner
// (docs/problems.md, "The problem page"). What a person asked for never
// changes, so this is how they take it back.
// Uses ../shared/common.js, and status, problem,
// problems, render, reload, who and drawing helpers from problem.js.
"use strict";

// The task the reader is about to take off or put back: {task, busy, error}.
let closing = null;

// canClose says whether the button makes sense. Work that is on the main
// branch stays there, so its task does too.
function canClose(t) {
  const p = problems.find((x) => x.id === problem) || {};
  return tools.has("desk_close") && !!p.owns && !(t.state === "merged" && !waitsToGoOut(t));
}

async function closeTask(t, open) {
  closing = { task: t.task, busy: true, error: "" }; render();
  try {
    await call("desk_close", { problem, task: t.task, ...(open ? { open: true } : {}) });
    closing = null;
    await reload();
  } catch (e) { closing = { task: t.task, busy: false, error: e.message }; }
  render();
}

function closeBox(t) {
  if (!canClose(t)) return null;
  const c = closing && closing.task === t.task ? closing : null;
  const err = c && c.error ? el("div", { class: "banner err", role: "alert", text: "Nothing changed: " + c.error }) : null;
  if (t.state === "closed") {
    return el("div", { class: "refuse" }, el("p", { class: "muted", text: "It is off the board, so nobody works on it." }), err,
      el("div", {}, el("button", { class: "btn", type: "button", disabled: !!(c && c.busy), text: c && c.busy ? "Putting it back…" : "Put it back on the board", onclick: () => closeTask(t, true) })));
  }
  if (!c) return el("div", {}, el("button", { class: "btn", type: "button", text: "Take it off the board…", onclick: () => { closing = { task: t.task, busy: false, error: "" }; render(); } }));
  const pulls = [...(t.attempts || []).map((a) => a.patch), ...(t.attention || []).map((a) => a.pull)].some((u) => u && !changeId(u));
  return el("div", { class: "refuse" },
    el("p", {}, el("b", { text: "Take it off the board? " }), [
      t.writing && !t.holder ? `${begin(who(t.writing))} is writing its tests now and loses it at once.` : t.holder ? `${begin(who(t.holder))} works on it now and loses it at once.` : inParts(t) ? "Its parts that aren't done go off the board with it." : "Nobody will work on it any more.",
      waitsToGoOut(t) ? `Its change leaves ${status.branch}, so no release brings it.` : "",
      pulls ? "Its pull requests stay open on GitHub until you close them." : "",
      "You can put it back later.",
    ].filter(Boolean).join(" ")), err,
    el("div", { class: "chips" }, el("button", { class: "btn bad", type: "button", disabled: c.busy, text: c.busy ? "Taking it off…" : "Take it off", onclick: () => closeTask(t, false) }),
      el("button", { class: "btn", type: "button", disabled: c.busy, text: "Cancel", onclick: () => { closing = null; render(); } })));
}
