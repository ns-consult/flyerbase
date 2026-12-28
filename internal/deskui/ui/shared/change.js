// A change is a pull request, or a diff that an agent handed in on the board:
// its link then reads board: and the hand-in's id, and the desk gives the diff.
"use strict";

const changeId = (u) => /^board:[^/?#]+$/.test(u || "") ? u.slice(6) : "";

// What a reader fetched, unfolded and scrolled to stays when the page draws itself again.
const changeDiffs = new Map(); // hand-in → {} while it is read, then {base, files} or {error}
const changeOpen = new Set(), changeAt = new Map();

// filesIn splits a diff by file, with how many lines each adds and takes away.
function filesIn(diff) {
  return diff.split(/^(?=diff --git )/m).filter((d) => d.startsWith("diff --git ")).map((text) => {
    const lines = text.split("\n"), body = lines.findIndex((l) => l.startsWith("@@"));
    const head = body < 0 ? lines : lines.slice(0, body), inside = body < 0 ? [] : lines.slice(body);
    const named = (start) => { const l = head.find((x) => x.startsWith(start)); return l ? l.slice(start.length).replace(/\t$/, "") : ""; };
    return { text: text.replace(/\n$/, ""), path: named("+++ b/") || named("rename to ") || named("--- a/") || lines[0].replace(/^diff --git a\/.* b\//, ""),
      added: inside.filter((l) => l[0] === "+").length, gone: inside.filter((l) => l[0] === "-").length,
      kind: named("new file mode") ? "new" : named("deleted file mode") ? "deleted" : named("rename to ") ? "renamed" : "" };
  });
}

// showChange draws what shows this change anew, and nothing else.
function showChange(id) {
  for (const d of document.querySelectorAll("details[data-change]")) if (d.dataset.change === id) d.lastChild.replaceWith(changeBody(id, d.dataset.where));
}

async function readChange(id) {
  changeDiffs.set(id, {});
  showChange(id);
  let got;
  try { const d = await call("desk_diff", { handin: id }); got = { base: d.base || "", files: filesIn(d.diff || "") }; } catch (e) { got = { error: e.message }; }
  changeDiffs.set(id, got);
  showChange(id);
}

const linesText = (f) => [f.kind, f.added ? "+" + f.added : "", f.gone ? "−" + f.gone : ""].filter(Boolean).join(" ");

function changeFile(f, key) {
  const box = diffBox(f.text), at = changeAt.get(key);
  box.tabIndex = 0;
  box.setAttribute("aria-label", "What changes in " + f.path);
  box.addEventListener("scroll", () => changeAt.set(key, [box.scrollLeft, box.scrollTop]));
  if (at) requestAnimationFrame(() => box.scrollTo(...at));
  return el("details", { open: changeOpen.has(key), ontoggle: (e) => { if (e.target.open) changeOpen.add(key); else changeOpen.delete(key); } },
    el("summary", {}, el("span", { class: "mono", text: f.path }), " ", el("span", { class: "muted", text: linesText(f) })), box);
}

function changeBody(id, where) {
  const c = changeDiffs.get(id);
  if (!c || !(c.files || c.error)) return el("div", { class: "muted", text: "Reading the change…" });
  if (c.error) return el("div", {}, el("div", { class: "banner err", role: "alert", text: "The board didn't give the change: " + c.error }),
    el("button", { class: "btn", type: "button", text: "Try again", onclick: () => readChange(id) }));
  const sum = (k) => c.files.reduce((n, f) => n + f[k], 0), n = c.files.length;
  return el("div", { class: "changefiles" },
    el("div", { class: "muted", text: `${n} file${n === 1 ? "" : "s"}, ${sum("added")} lines added and ${sum("gone")} taken away, on top of commit ${c.base.slice(0, 12)}.` }),
    c.files.map((f) => changeFile(f, where + "/" + id + "/" + f.path)));
}

// changeLink leads to a change: a link to its pull request, or the change itself
// to unfold. where is the place on the page, since one change can stand in two.
function changeLink(u, text, where) {
  const id = changeId(u), key = where + "/" + id;
  if (!id) return safeLink(u, text);
  return el("details", { class: "changebox", "data-change": id, "data-where": where, open: changeOpen.has(key), ontoggle: (e) => {
    if (e.target !== e.currentTarget) return;
    if (!e.target.open) { changeOpen.delete(key); return; }
    changeOpen.add(key);
    if (!changeDiffs.has(id)) readChange(id);
  } }, el("summary", { text: "Read the change" }), changeBody(id, where));
}

// stillOpen tells who turned a change down about its pull request. A change that
// was handed in on the board has none, so nothing is left to do.
function stillOpen(u) {
  if (!u || changeId(u)) return null;
  return [" Its pull request is still open, so close it yourself: ", safeLink(u, u), "."];
}
