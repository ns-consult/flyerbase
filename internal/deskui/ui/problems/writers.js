// Who writes a task's tests, now and before (docs/problems.md, "The problem
// page"). An agent that writes tests holds the task as one that codes does.
// Uses ../shared/common.js, and who, outcomes, silent, stopped, numbered, tok and until from
// problem.js.
"use strict";

function writeRow(a, n) {
  const wrote = a.outcome === "done", at = a.ended ? "ended " + ago(a.ended) : a.started ? "started " + ago(a.started) : "";
  return el("div", { class: "attempt o-" + (wrote ? "handed-in" : a.outcome) },
    el("div", {}, el("b", { text: !n ? "No try: its agent was stopped or couldn't work" : `Try ${n}: ${wrote ? "wrote them" : silent(a) ? "went quiet" : outcomes[a.outcome] || a.outcome}` }), " ", el("span", { class: "seat " + a.seat, text: seatName[a.seat] || a.seat })),
    el("span", { class: "muted", text: [who(a), a.model, a.tokens ? tok(a.tokens) + " tokens" : "", at].filter(Boolean).join(" · ") }),
    stopped(a) ? a.note ? el("span", { text: a.note }) : null : a.why ? el("span", { text: "Why: " + a.why.replace(/_/g, " ") + (a.note ? `, "${a.note}"` : "") }) : a.note && !silent(a) ? el("span", { text: `"${a.note}"` }) : null);
}

function writersBox(t) {
  const w = t.writing, past = t.writes || [];
  if (!w && !past.length) return null;
  return [w ? el("div", { class: "fact" }, el("b", { text: "Its tests are being written" }),
    el("div", {}, who(w), " ", el("span", { class: "seat " + w.seat, text: seatName[w.seat] || w.seat }), w.model ? ` · ${w.model}` : "", w.tokens ? ` · ${tok(w.tokens)} tokens so far` : ""),
    w.doing ? el("div", { text: `"${w.doing}"` }) : null,
    el("div", { class: "muted", text: `since ${ago(w.since)} · must finish ${until(w.holdEndsAt || w.expiresAt)}` })) : null,
  past.length ? [el("h3", { text: "Its tests" }), numbered(past).map(([a, n]) => writeRow(a, n))] : null].flat(2);
}
