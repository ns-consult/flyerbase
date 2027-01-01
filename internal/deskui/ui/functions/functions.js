// An app's functions, for the people who build it: what runs, what it wrote last, and the
// names of its secrets, to set or delete one. config.project.functions says where: [{name, at,
// app}], one for the app and one for its beta, with the address of each as app. At that place
// are GET state, which answers {deployed, running, functions, notes, lines, secrets} (package
// environments, AppFunctions), and PUT and DELETE secrets/{name}. Whoever serves it says who
// may. No answer has the value of a secret. Uses ../shared/common.js.
"use strict";

const S = { place: 0, is: null, removing: "", busy: false, error: "", said: "", name: "", value: "" };
// turn counts what was asked for, so that a late answer to an earlier question is dropped.
let turn = 0;

const places = () => (config.project && config.project.functions) || [];
const BAD = ["ERROR", "CRITICAL", "ALERT", "EMERGENCY"];

async function work(f) {
  const mine = ++turn;
  S.busy = true; S.error = ""; S.said = ""; render();
  try { await f(() => mine === turn); } catch (e) { if (mine === turn) S.error = e.message; }
  if (mine !== turn) return;
  S.busy = false; render();
}

async function read(still) {
  const is = await askApp(places()[S.place].at, "GET", "state");
  if (still()) S.is = is;
}

function open(place) {
  Object.assign(S, { place, is: null, removing: "", name: "", value: "" });
  work(read);
}

// change sets or deletes a secret, and reads the list again.
function change(method, name, body, said) {
  work(async (still) => {
    await askApp(places()[S.place].at, method, "secrets/" + encodeURIComponent(name), body);
    if (!still()) return;
    Object.assign(S, { name: "", value: "", removing: "", said });
    await read(still);
  });
}

const button = (text, onclick, cls) => el("button", { class: "btn" + (cls || ""), type: "button", disabled: S.busy, text, onclick });

function runs() {
  const { deployed, running, functions, notes } = S.is, at = places()[S.place].app;
  const out = [el("h2", { text: "What runs" })];
  if (!deployed) out.push(el("p", { class: "muted", text: "No functions yet. They are code that runs on the server, for what a page can't do by itself, such as taking a payment. Ask your agent for one: it goes in functions/index.js of the app's folder." }));
  else if (!running) out.push(el("p", { class: "muted" }, "They sleep, as the app does when nobody uses it. ", at ? el("a", { href: at, target: "_blank", rel: "noopener", text: "Open it" }) : "Open it", " to wake them, and then press Refresh."));
  else if (!functions) out.push(el("p", { class: "muted", text: "They are starting. Press Refresh in a moment." }));
  else if (functions.length) out.push(el("ul", { class: "fnlist" }, functions.map((f) => el("li", {}, el("span", { class: "mono name", text: f }), at ? copyButton("Copy the address of " + f, () => `${at}/functions/${f}`, "Copied", "btn") : null))));
  else out.push(el("p", { text: "None of them runs. Look below at what they wrote." }));
  if (notes.length) out.push(el("div", { class: "banner warn" }, notes.map((n) => el("div", { text: n }))));
  return el("section", { class: "card" }, out);
}

function wrote() {
  const { running, lines } = S.is;
  const list = lines.length ? el("ol", { class: "fnlog", tabindex: "0", "aria-label": "What they wrote" }, lines.map((l) => el("li", { class: BAD.includes(l.severity) ? "bad" : "" }, el("time", { datetime: l.time, text: new Date(l.time).toLocaleString() }), l.text))) : null;
  return el("section", { class: "card" }, el("h2", { text: "What they wrote" }), list || el("p", { class: "muted", text: running ? "Nothing yet." : "Nothing to show while they sleep." }),
    el("p", { class: "muted", text: "The newest lines are at the end. What they wrote before the app slept, or before its last version, isn't kept." }));
}

function secrets() {
  const where = places()[S.place].name;
  const name = el("input", { name: "name", required: true, maxlength: "100", pattern: "[A-Za-z_][A-Za-z0-9_]*", autocomplete: "off", autocapitalize: "characters", spellcheck: "false", placeholder: "STRIPE_KEY", oninput: (ev) => { S.name = ev.target.value; } });
  const value = el("input", { name: "value", type: "password", required: true, autocomplete: "new-password", oninput: (ev) => { S.value = ev.target.value; } });
  name.value = S.name; value.value = S.value;
  const row = (s) => S.removing === s.name
    ? el("li", {}, el("span", { class: "name" }, "Delete ", el("span", { class: "mono", text: s.name }), "? Functions that need it stop working."), el("span", { class: "acts" }, button("Yes, delete it", () => change("DELETE", s.name, undefined, `${s.name} is deleted.`), " bad"), button("Cancel", () => { S.removing = ""; render(); })))
    : el("li", {}, el("span", { class: "name" }, el("span", { class: "mono", text: s.name }), s.set ? el("span", { class: "muted", title: new Date(s.set).toLocaleString(), text: " set " + ago(s.set) }) : null), button("Delete…", () => { S.removing = s.name; render(); }));
  // A value that was pasted often ends with a line break, which no key has.
  const set = (ev) => { ev.preventDefault(); const n = S.name.trim(); change("PUT", n, { value: S.value.replace(/[\r\n]+$/, "") }, `${n} is set for ${S.place ? "beta" : "the app"}. The functions start again with it.`); };
  return el("aside", { class: "card panel", id: "secrets" }, el("h2", { text: "Secrets" }),
    el("p", { class: "muted", text: "Keys that the functions use, such as the one of a payment service. Nobody can read a value here again, you included, so keep it where you got it. Your agents aren't shown it, but the code that they write can read it." }),
    places().length > 1 ? el("p", { class: "muted", text: S.place ? "These are for beta. Many services have a second key for trying things out, which belongs here." : "These are for the app that everybody uses. Beta has secrets of its own." }) : null,
    S.is.secrets.length ? el("ul", { class: "fnlist" }, S.is.secrets.map(row)) : el("p", { text: "None yet." }),
    el("form", { class: "fnset", onsubmit: set }, el("label", {}, "Name", name), el("label", {}, "Value", value), el("button", { class: "btn pri", disabled: S.busy, text: places().length > 1 ? `Set it for ${where === "Beta" ? "beta" : where.toLowerCase()}` : "Set it" }),
      el("p", { class: "muted", text: "A name that is there gets the new value." })));
}

function render() {
  const main = document.getElementById("main"), ps = places();
  if (!ps.length) {
    main.replaceChildren(el("h1", { text: "Functions" }), el("p", { class: "muted", text: "There are no functions to show here." }));
    return;
  }
  const seg = ps.length > 1 ? el("div", { class: "seg", role: "group", "aria-label": "Whose functions" }, ps.map((x, i) => el("button", { type: "button", "aria-pressed": i === S.place ? "true" : "false", text: x.name, onclick: () => open(i) }))) : null;
  const out = [el("div", { class: "dhead" }, el("h1", { text: "Functions" }), el("div", { class: "acts" }, seg, button(S.busy ? "Loading…" : "Refresh", () => work(read)))),
    S.error ? el("div", { class: "banner err", role: "alert", text: S.error }) : null,
    S.said ? el("div", { class: "banner ok", role: "status", text: S.said }) : null,
    S.is ? el("div", { class: "split2" }, el("div", { class: "areas" }, runs(), wrote()), secrets()) : null];
  const typing = document.activeElement?.closest?.(".fnset") && document.activeElement.name;
  main.replaceChildren(...out.filter(Boolean));
  const log = main.querySelector(".fnlog");
  if (log) log.scrollTop = log.scrollHeight;
  if (typing) main.querySelector(`.fnset [name=${typing}]`)?.focus();
}

document.addEventListener("DOMContentLoaded", async () => {
  await loadConfig();
  renderWho();
  if (!places().length) { render(); return; }
  // ?in=Beta opens beta's, for a link from elsewhere.
  const at = places().findIndex((x) => x.name === new URLSearchParams(location.search).get("in"));
  open(Math.max(0, at));
});
