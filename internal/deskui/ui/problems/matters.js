// Where a person matters most: the few items that the desk picks (matters in the status
// feed, docs/problems.md, "Where a person matters most"). Nothing waits for it.
// Uses ../shared/common.js, and taskTitle, pickTask and picked.
"use strict";

// firstOf is the start of what an agent wrote, whole sentences if they are short enough.
function firstOf(text, most) {
  const t = named(withoutIds(text)).replace(/\s+/g, " ").trim();
  if (t.length <= most) return t;
  const cut = t.slice(0, most), end = Math.max(cut.lastIndexOf(". "), cut.lastIndexOf("? "));
  return end > most / 3 ? cut.slice(0, end + 1) + " …" : cut.slice(0, cut.lastIndexOf(" ")) + " …";
}

// matterText is why, in a few words, what there is to it, and what to press.
function matterText(m) {
  switch (m.why) {
    case "disagree": return ["Agents disagree", [status && status.untested ? "It is finished. " : "Its change passed every test. ", el("b", { text: begin(agentName(m.agent, shared(m.agent))) }), ` read it and objects: "${firstOf(m.says, 220)}"`], "Judge for yourself"];
    case "touches": return [`It changes ${listed(m.touches || [])}`, ["Its change passed every test. A mistake there does the most harm, so it is worth a look."], "Look at it"];
    case "unbroken": return ["Nobody has broken its tests yet", [`Agents tried ${count(m.fakes, "wrong fix", "wrong fixes")}, and the tests caught ${m.fakes === 1 ? "it" : "all of them"}. What did they not think of?`], "Try to break it"];
    default: return null; // a newer desk knows more
  }
}

function mattersBox(s) {
  const rows = (s.matters || []).map((m) => [m, matterText(m)]).filter(([m, x]) => x && s.tasks.some((t) => t.task === m.task));
  if (!rows.length) return null;
  return el("section", { class: "card" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Where a person matters most" }), el("span", { class: "muted", text: "nothing waits for you here, but a look is worth the most" }))),
    rows.map(([m, [why, what, go]]) => el("div", { class: "need matter" },
      el("span", { class: "glyph", "aria-hidden": "true", text: m.why === "unbroken" ? "?" : "◉" }),
      el("div", {}, el("b", { text: `${taskTitle(s, m.task)}: ` }), why + ".", el("div", {}, what),
        el("button", { class: "btn", type: "button", "data-keep": "matter-" + m.task, text: go, onclick: () => showMatter(m) })))));
}

// showMatter opens the item where that is told: at the box to break it, or its tries.
function showMatter(m) {
  if (picked !== m.task) pickTask(m.task);
  const p = document.querySelector(m.why === "unbroken" ? ".panel .angles" : ".panel .tries") || document.querySelector(".panel");
  if (p) p.scrollIntoView({ block: "start", behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });
}
