// How a person would break an item (docs/problems.md, "How would you break this?"), in
// its panel: a box for one sentence, and what came of each. The next agent that attacks the
// item's tests tries it or, once those are locked, the one that reads its change.
// Uses ../shared/common.js, draftOf and canSay from agents.js, and render and reload.
"use strict";

const allAngles = new Set(); // items whose whole list is open
const ANGLE_MOST = 300, ANGLE_NAME = "flyerbase.desk.calledBy";

// calledBy is what the reader wanted to be called last time, kept in this browser.
function calledBy(name) {
  try {
    if (name === undefined) return localStorage.getItem(ANGLE_NAME) || "";
    if (name) localStorage.setItem(ANGLE_NAME, name); else localStorage.removeItem(ANGLE_NAME);
  } catch { /* a browser that keeps nothing */ }
  return name || "";
}

const angleBy = (a) => a.name || (a.holder === viewer() ? "You" : "Somebody who works on this");

// angleSays is what came of an angle: how good that is, a short word for it, a sentence and,
// if something got through, a word for whoever thought of it.
function angleSays(t, a) {
  const by = a.agent ? agentName(a.agent, shared(a.agent)) : "An agent", you = !a.name && a.holder === viewer();
  const thanks = `${you ? "You" : a.name || "Somebody who works on this"} found what everybody had missed.`;
  const next = a.next === "attack" ? "The next agent that attacks its tests tries this." : a.next === "read" ? "The agent that reads its finished change tries this." : "";
  switch (a.state) {
    case "checking": return ["wait", "Being tried", `${begin(by)} wrote code that goes wrong in this way. Next, the checker sees whether the tests notice.`];
    case "held": return ["ok", a.by === "read" ? "The change held" : "The tests held", a.by === "read" ? `${begin(by)} tried this on the finished change, and it doesn't go wrong.` : `${begin(by)} wrote code that goes wrong in this way, and the tests caught it.`];
    case "past": return ["bad", "It got through", a.by === "read" ? `${begin(by)} tried this on the finished change, and it does go wrong.`
      : `Code that goes wrong in this way got past the tests.${t.spec ? "" : " Stronger tests come next."}`, thanks];
    case "caught": return ["ok", "It got through, and is caught now", `Code that goes wrong in this way got past the tests. The newer tests catch it.`, thanks];
    case "no-fake": return ["wait", "Can't happen here", `${begin(by)} looked at this and says that no code for this item can go wrong in this way.`];
    case "unclear": return ["wait", "Not clear yet", "An agent tried this, and its try didn't run, so it says nothing." + (next ? " " + next : "")];
    case "missed": return ["wait", "Not tried", "No agent said anything of this one, and none comes to it any more."];
    default: return ["wait", "Waits for an agent", next];
  }
}

function angleRow(t, a) {
  const [how, word, text, thanks] = angleSays(t, a);
  return el("li", { class: "fk f-" + how },
    el("b", { text: `"${a.text}"` }),
    el("span", { class: "muted", text: `${angleBy(a)} · ${ago(a.at)}` }),
    el("span", {}, el("b", { class: "fkn", text: word + ". " }), text),
    thanks ? el("span", { class: "won", text: thanks }) : null,
    a.says ? el("span", { text: `In its words: "${withoutIds(a.says)}"` }) : null);
}

async function sendAngle(s, t, key) {
  const d = draftOf(key), name = (d.name ?? calledBy()).trim();
  d.busy = true; d.error = ""; render();
  try {
    await call("desk_say", { problem: s.problem, task: t.task, angle: true, text: d.text.trim().replace(/\s+/g, " "), ...(name ? { name } : {}) });
    calledBy(name);
    drafts.delete(key);
    await reload();
  } catch (e) { d.error = e.message; d.busy = false; }
  render();
}

function angleForm(s, t) {
  const key = "angle-" + t.task, d = draftOf(key);
  const go = el("button", { class: "btn pri", type: "button", "data-keep": "send-" + key, text: d.busy ? "Sending…" : "Have an agent try it", onclick: () => sendAngle(s, t, key) });
  const ready = () => { go.disabled = d.busy || !d.text.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("textarea", { rows: 2, maxlength: ANGLE_MOST, "aria-label": "How would you break this? One sentence", placeholder: "One sentence, like: two people save at the same moment", "data-keep": key, disabled: d.busy, text: d.text,
      oninput: (e) => { d.text = e.target.value; ready(); } }),
    el("label", { class: "muted" }, "Your name, if you want to be named ", el("input", { type: "text", maxlength: 40, "data-keep": "name-" + key, disabled: d.busy, value: d.name ?? calledBy(), oninput: (e) => { d.name = e.target.value; } })),
    d.error ? el("div", { class: "banner err", role: "alert", text: named(d.error) }) : null,
    el("span", { class: "muted", text: `${s.visibility === "public" ? "Anyone can read" : "Everybody who sees this problem can read"} your sentence and that name, and neither can be taken back.` }),
    el("div", { class: "chips" }, go));
}

// anglesBox is the whole of it for an item. A desk that knows no angles says nothing of who
// tries the next one, and then there is no box.
function anglesBox(s, t) {
  const list = (t.angles || []).slice().reverse(), all = allAngles.has(t.task);
  if (!t.triesNext && !list.length) return null;
  return el("section", { class: "angles", "aria-label": "How would you break this?" },
    el("h3", { text: "How would you break this?" }),
    t.triesNext ? el("p", { class: "muted", text: `Say what could go wrong for the people who use it. ${t.triesNext === "attack" ? "The next agent that attacks its tests is asked to try it" : "The agent that reads its finished change is asked to try it"}, and what came of it shows here.` }) : null,
    list.length ? el("ul", { class: "fks" }, (all ? list : list.slice(0, LAST_NOTES)).map((a) => angleRow(t, a))) : null,
    list.length > LAST_NOTES ? el("button", { type: "button", class: "link", "data-keep": "angles-" + t.task, text: all ? "Show the latest only" : `Show all ${list.length}`,
      onclick: () => { if (all) allAngles.delete(t.task); else allAngles.add(t.task); render(); } }) : null,
    !t.triesNext ? null : canSay() ? angleForm(s, t)
      : el("p", {}, viewer() ? [el("a", { href: "../join/", text: "Join this problem" }), " to add yours."] : "Sign in at the top of the page to add yours."));
}
