// Releases of a project whose service puts its versions online: what is on beta goes out
// at once, and an earlier release can come back (docs/projects.md, "A board for each
// project"). It shows in place of approving single changes. The service answers at
// config.project.releases, with where the branches stand, and takes {on, commit} there: the
// version to put online, and the release that it follows. Uses ../shared/common.js, and
// got, changeCard, load, mapHref, render and titleOf from release.js.
"use strict";

let line = null; // {beta, main, same, waiting, releases, betaAddress, secrets, secretsAt}
// What is about to go online: {commit, on, back, busy, error}, and what came of the last.
let going = null, went = "";

const ownReleases = () => !!(config.project && config.project.releases);

async function askReleases(body) {
  const r = await fetch(config.project.releases, body ? { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) } : {});
  const b = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(b.error || `The service answered ${r.status}.`);
  return b;
}

async function loadLine() {
  if (!ownReleases()) return;
  line = await askReleases();
  // Not a question any more about something else than there is now.
  if (going && !going.busy && (going.on !== line.main || !going.back && going.commit !== line.beta)) {
    going = null; went = "Something new came in meanwhile, so look again.";
  }
}

async function putOut() {
  const g = going, n = got.changes.length;
  g.busy = true; g.error = ""; went = ""; render();
  try {
    line = await askReleases({ on: g.on, commit: g.commit });
    went = g.back ? "The earlier version is online again. What came after it waits on beta." : `Released${n ? `: ${n === 1 ? "one change" : n + " changes"}` : ""}. It is online now.`;
    going = null;
    await load();
  } catch (e) { g.error = e.message; g.busy = false; }
  render();
}

// sure asks once more before a version goes to everybody who uses the app.
function sure(words) {
  const g = going;
  return el("div", { class: "refuse" }, el("p", { text: words }), g.error ? el("div", { class: "banner err", role: "alert", text: g.error }) : null,
    el("div", { class: "chips" }, el("button", { class: "btn pri", type: "button", "data-keep": "sure", disabled: g.busy, text: g.busy ? "Putting it online…" : g.back ? "Yes, put it back" : "Yes, release it", onclick: putOut }),
      el("button", { class: "btn", type: "button", disabled: g.busy, text: "Cancel", onclick: () => { going = null; render(); } })));
}

const ask = (commit, back) => { going = { commit, on: line.main, back, busy: false, error: "" }; went = ""; render(); };

// loose are the versions that belong to no finished item: they came without one, or theirs
// was sent back.
const loose = () => line.waiting.filter((w) => !got.changes.some((c) => c.task === w.task));

// noReview says that nobody but its maker has looked at a change yet.
function noReview() {
  const at = config.project.agents;
  return el("p", { class: "muted" }, "No other agent has reviewed it yet. ", at ? el("a", { href: at, text: "Connect a second one" }) : null, at ? ", and it does that by itself." : null);
}

// lookBox says what was checked before a change went to beta, and what in it is worth a
// look: who may do what, and code from other sites.
const checkedText = { code: "no mistakes that stop its code", files: "no missing files", keys: "no keys in its files" };
function lookBox(c) {
  if (!ownReleases()) return null;
  const places = c.readFirst || [], ok = (c.checks || []).map((k) => checkedText[k]).filter(Boolean);
  return el("div", {},
    places.length ? el("div", { class: "banner warn" }, el("b", { text: "Look at this yourself." }), places.slice(0, 6).map((p) => el("div", { class: "said" }, `${p.why}. `, el("code", { text: p.path }))),
      places.length > 6 ? el("div", { class: "said", text: `And ${places.length - 6} more like it.` }) : null) : null,
    ok.length ? el("p", { class: "muted", text: `Checked before it went to beta: ${ok.length > 1 ? ok.slice(0, -1).join(", ") + " and " : ""}${ok[ok.length - 1]}.` }) : null);
}

function outBox() {
  const n = got.changes.length, rest = loose(), app = config.project.app, no = got.changes.filter(objected);
  const try_ = line.betaAddress ? el("a", { class: "btn", href: line.betaAddress, target: "_blank", rel: "noopener", text: "Open beta" }) : null;
  if (line.same || !line.waiting.length) return el("section", { class: "card request" }, el("p", { text: "Beta and the app are the same. What your agents finish shows here first." }), try_);
  return el("section", { class: "card request" },
    el("p", { text: `${n ? `${n === 1 ? "One finished item is" : n + " finished items are"} on beta` : "Something new is on beta"}, and nobody who uses the app sees ${n > 1 ? "them" : "it"} yet. Try ${n > 1 ? "them" : "it"} there first: beta has data of its own.` }),
    rest.length ? el("details", {}, el("summary", { text: n ? `Also on beta: ${rest.length === 1 ? "one more change" : rest.length + " more changes"}` : "What it is" }),
      el("ul", {}, rest.map((w) => el("li", { text: `${w.title} (${ago(w.at)}${w.task ? ", its item isn't finished" : ""})` })))) : null,
    no.length ? el("div", { class: "banner warn", role: "note" }, el("b", { text: no.length === 1 ? `An agent objects to ${n === 1 ? "it" : "one of them"}. ` : `Agents object to ${no.length} of them. ` }), "Read why before you release: ",
      no.flatMap((c, i) => [i ? ", " : "", el("a", { href: "#change-" + c.task, text: c.title || c.task })]), ".") : null,
    (line.secrets || []).length ? el("div", { class: "banner", role: "note" }, `Beta has ${line.secrets.length === 1 ? "a secret" : "secrets"} that the app lacks: ${line.secrets.join(", ")}. What needs ${line.secrets.length === 1 ? "it" : "them"} won't work after a release. `,
      el("a", { href: line.secretsAt, text: "Set it for the app" })) : null,
    going && !going.back ? sure(`Everything on beta goes to ${app ? app.replace(/^https:\/\//, "") : "the app"} now, for everybody who uses it. You can put the version before back afterwards.`)
      : el("div", { class: "chips" }, try_, el("button", { class: "btn pri", type: "button", disabled: !!(going && going.busy), text: n > 1 ? `Release all ${n}` : "Release it", onclick: () => ask(line.beta, false) })));
}

// backBox gives a finished item back to the agents, with what is wrong with it.
let back = null; // {handin, reason, busy, error}
function backBox(c) {
  const b = back;
  if (!ownReleases() || !tools.has("desk_reject")) return null;
  if (!b || b.handin !== c.handin) return el("div", {}, el("button", { class: "btn", type: "button", text: "Not right yet…", disabled: !!(b && b.busy), onclick: () => { back = { handin: c.handin, reason: "", busy: false, error: "" }; went = ""; render(); } }));
  const go = el("button", { class: "btn pri", type: "button", text: b.busy ? "Sending it back…" : "Send it back", onclick: async () => {
    b.busy = true; b.error = ""; render();
    try {
      await call("desk_reject", { problem, handin: c.handin, reason: b.reason.trim() });
      went = `"${c.title || c.task}" is back on the roadmap. The next agent that takes it reads what you wrote.`; back = null;
      await load();
    } catch (e) { b.error = e.message; b.busy = false; }
    render();
  } });
  const ready = () => { go.disabled = b.busy || !b.reason.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("label", {}, el("b", { text: "What isn't right yet?" }), el("textarea", { rows: 3, maxlength: 1000, "data-keep": "back-" + c.handin, disabled: b.busy, placeholder: "The list should start with today", text: b.reason, oninput: (e) => { b.reason = e.target.value; ready(); } })),
    el("p", { class: "muted", text: "What is built stays on beta until an agent has put it right, and a release before that takes it along." }),
    b.error ? el("div", { class: "banner err", role: "alert", text: b.error }) : null,
    el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", disabled: b.busy, text: "Cancel", onclick: () => { back = null; render(); } })));
}

function historyBox() {
  const all = line.releases, name = (r, i) => i === all.length - 1 && r.source === r.commit ? "Before the first release" : `Release ${ago(r.at)}`;
  if (all.length < 2) return null;
  return el("section", { class: "card" }, el("h2", { text: "Releases" }),
    el("ul", { class: "releases" }, all.map((r, i) => el("li", {}, el("div", { class: "cardhead" },
      el("div", { class: "grow" }, el("b", { text: name(r, i) }), el("div", { class: "muted", text: [r.by ? "by " + personName(r.by) : "", r.back ? "put an earlier version back" : ""].filter(Boolean).join(" · ") })),
      i === 0 ? el("span", { class: "chip ok", text: "online" })
        : r.source === all[0].source ? null : el("button", { class: "btn", type: "button", disabled: !!(going && going.busy), text: i === 1 && !all[0].back ? "Undo the last release" : "Put this version back", onclick: () => ask(r.commit, true) })),
    going && going.back && going.commit === r.commit ? sure("The app looks and works as it did then, for everybody who uses it. What people wrote stays. What came later waits on beta and can go out again.") : null))));
}

function projectPart() {
  if (!line) return [];
  return [went ? el("div", { class: "banner ok", role: "status", text: went }) : null, outBox(), got.changes.map(changeCard), historyBox()];
}
