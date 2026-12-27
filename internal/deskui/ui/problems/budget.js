// A problem's token budget on its page: for all the work there ever is, or one that
// renews (docs/problems.md, "A token budget"). Uses ../shared/common.js, and tok,
// range and spentText from problem.js, and clock from agents.js.
"use strict";

// How far back a budget that renews counts, by its budgetPer.
const budgetSpans = { day: "24 hours", week: "7 days", month: "30 days" };
const renews = (s) => !!s.budgetPer;
// Where only the owner's side counts against it, members' tokens still show in s.tokens.
const ownersOnly = (s) => s.budgetCounts === "owner";
const spanText = (per) => budgetSpans[per] || per;

function budgetSpent(s) { return renews(s) ? (s.budgetSpent || 0) >= s.budget : (s.attention || []).some((a) => a.reason === "budget-spent"); }

// spentLine says what a spent budget means. One that renews needs nobody.
function spentLine(s) {
  if (!renews(s)) return "The token budget is spent, so no new work is given out.";
  return s.budgetFreeAt ? `The token budget is spent for now, so no new work is given out until ${clock(s.budgetFreeAt)}.`
    : "The token budget is spent for now, so no new work is given out. When there is more depends on work that still goes on.";
}

// countedBar shows what counts against a budget that renews, or that only the owner's
// side counts against. The forecast is for all the tasks left, whoever does them, so it
// has no place on it.
function countedBar(s) {
  const spent = s.budgetSpent || 0, full = budgetSpent(s), used = el("span", { class: "b-used" });
  used.style.width = Math.min(100, (100 * spent) / s.budget) + "%";
  const words = `${tok(spent)} of ${tok(s.budget)} ${s.untold ? "counted" : "spent"} ` + (renews(s) ? `in the last ${spanText(s.budgetPer)}` : "so far") + (ownersOnly(s) ? ", by the owner's agents and the house agents" : "");
  return el("div", { class: "budget" + ((s.attention || []).some((a) => a.reason === "budget-low" || a.reason === "budget-spent") ? " low" : "") },
    el("div", { class: "brow" }, el("b", { text: "Token budget" }), el("span", { class: "muted", text: words + (ownersOnly(s) ? ". What members spend doesn't count." : "") })),
    el("div", { class: "bbar", role: "img", "aria-label": words }, used),
    full ? el("span", { text: spentLine(s) }) : null);
}

// fits says whether the forecast fits in what is left of the budget. One that
// renews says nothing about that, nor does one that members' work doesn't count against.
function fits(s) {
  const f = s.forecast || {};
  if (!s.budget || renews(s) || ownersOnly(s) || !f.tokensLow) return "";
  const room = s.budget - (s.tokens || 0);
  if (f.tokensHigh <= room) return s.untold ? `the count leaves ${tok(room)}` : `fits in the ${tok(Math.max(0, room))} left`;
  if (f.tokensLow <= room) return `may not fit in the ${tok(Math.max(0, room))} left`;
  return `won't fit in the ${tok(Math.max(0, room))} left`;
}

// budgetBar shows the budget: what is spent, and the forecast's range on
// top of it, against the budget's end.
function budgetBar(s) {
  if (!s.budget) return null;
  if (renews(s) || ownersOnly(s)) return countedBar(s);
  const f = s.forecast || {}, spent = s.tokens || 0;
  const scale = Math.max(s.budget, spent + (f.tokensHigh || 0));
  const pct = (n) => Math.min(100, (100 * n) / scale) + "%";
  const used = el("span", { class: "b-used" }); used.style.width = pct(spent);
  const lo = el("span", { class: "b-low" }); lo.style.width = pct(f.tokensLow || 0);
  const hi = el("span", { class: "b-high" }); hi.style.width = pct(Math.max(0, (f.tokensHigh || 0) - (f.tokensLow || 0)));
  const end = el("span", { class: "b-end", title: "budget" }); end.style.left = pct(s.budget);
  const low = (s.attention || []).some((a) => a.reason === "budget-low" || a.reason === "budget-spent");
  return el("div", { class: "budget" + (low ? " low" : "") },
    el("div", { class: "brow" }, el("b", { text: "Token budget" }),
      el("span", { class: "muted", text: f.tokensLow ? `spent, then the forecast for the tasks left; the line is the budget of ${tok(s.budget)}` : s.untold && !spent ? `the budget is ${tok(s.budget)}; nothing is counted yet` : `${spentText(s)} of ${tok(s.budget)} spent` })),
    el("div", { class: "bbar", role: "img", "aria-label": `${spentText(s)} spent of a ${tok(s.budget)} budget` + (f.tokensLow ? `, ${range(f.tokensLow, f.tokensHigh, tok)} more forecast` : "") }, used, lo, hi, end));
}
