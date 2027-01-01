// The release page: what passed on a problem and isn't on the main branch
// yet, one card per change, in words for someone who doesn't read code first
// and with what a reviewer needs behind a fold. It reads desk_changes
// (docs/problems.md, "What a release would bring").
"use strict";

let problems = [], problem = "", got = null; // desk_changes' answer
let live = false, stopFeed = null, following = "", heardFeed = "", lastRead = 0;
const unfolded = new Set(); // tasks whose checks are open
// The change that the reader is sending back: {card, view, opened, shown, busy,
// error}, and what came of the last one.
let sending = null, sent = null;

const everyChange = () => [...got.changes, ...(got.waiting || [])];
const titleOf = (task) => { const c = everyChange().find((x) => x.task === task); return c ? c.title || task : task; };
const mapHref = (task) => "../problems/?" + new URLSearchParams({ problem, task });

function maker(by) {
  const kin = everyChange().flatMap((c) => [c.by, ...(c.readings || []).flatMap((r) => [r, r.test && r.test.opinion || r])]).some((o) => o.agent && o.agent !== by.agent && agentName(o.agent) === agentName(by.agent));
  return by.agent ? agentName(by.agent, kin) : by.holder.startsWith("agent:") ? by.holder.slice(6) : personName(by.holder);
}

// checksOf is what stands behind a change's pass: its tests, how much of the
// new code they run, what they are known to miss and where to read first.
function checksOf(c) {
  const c0 = c.coverage, fakes = c.gap ? once(c.gap.fakes || [], (f) => f.patch) : [], places = c.readFirst || [];
  const tests = (c.tests || []).flatMap((p) => p.tests || []);
  return el("div", { class: "checked" },
    tests.length ? el("div", {}, el("b", { text: `It passed ${tests.length === 1 ? "its locked test" : `its ${tests.length} locked tests`}` }),
      (c.tests || []).map((p) => el("div", { class: "mono", text: `${p.package}: ${(p.tests || []).join(", ")}` }))) : null,
    c0 && c0.statements > 0 ? el("div", {}, el("div", { text: `The tests run ${c0.run} of its ${c0.statements} new statements.` }), coverageBar(c0)) : null,
    fakes.length ? el("div", { class: "banner info" }, el("b", { text: "What its tests don't notice. " }),
      `${fakes.length === 1 ? "A wrong fix is" : fakes.length + " wrong fixes are"} known to pass them (${fakes.map((f) => f.name).filter(Boolean).join(", ")}). Check that this isn't one like ${fakes.length === 1 ? "it" : "them"}.`) : null,
    places.length ? el("div", { class: "places" }, el("b", { text: "Where to look first" }),
      el("span", { class: "muted", text: "The tests can't say whether these places are right. None is a fault by itself." }),
      Object.keys(placeText).concat([...new Set(places.map((p) => p.kind))].filter((k) => !placeText[k])).map((k) => {
        const list = places.filter((p) => p.kind === k);
        return list.length ? el("div", { class: "places" }, el("span", { class: "kind", text: placeText[k] || k }), list.map(placeRow)) : null;
      })) : null);
}

// demoBox shows what a change does, before it and with it. A spec without a
// demo has its locked tests to say so.
function demoBox(c) {
  const d = c.demo || {}, n = (c.tests || []).reduce((sum, p) => sum + (p.tests || []).length, 0);
  if (d.before || d.after) {
    return el("div", { class: "demo" }, d.watch ? el("p", {}, el("b", { text: "Watch: " }), d.watch) : null,
      el("div", { class: "sides" }, d.before ? shownSide("Before", d.before, d.after) : null, d.after ? shownSide("After", d.after, d.before) : null));
  }
  return n ? el("p", { class: "muted", text: `It has no before and after to look at. ${n === 1 ? "Its locked test" : `Its ${n} locked tests`} failed before the change and ${n === 1 ? "passes" : "pass"} with it.` }) : null;
}

// readingsBox is what other agents said when they read a change, objections
// first. Nothing waits for one, so a change can be here before anybody read it.
const objected = (c) => (c.readings || []).some((r) => r.objects);
function readingsBox(c) {
  const all = c.readings || [];
  if (!all.length && ownReleases()) return noReview();
  if (!all.length) return got.getsRead ? el("p", { class: "muted", text: "No other agent has read it yet." }) : null;
  return [...all.filter((r) => r.objects), ...all.filter((r) => !r.objects)].map((r) => readingRow(r, maker, sendBackBox(c, r)));
}

// sendBackBox lets a person take over the test that shows what is wrong with a
// change. That is a lock on it like any other, so the desk wants every test file
// opened first, and it turns the change down.
function sendBackBox(c, r) {
  const t = r.test, p = problems.find((x) => x.id === problem);
  if (!t || t.result !== "shown" || !t.card) return null;
  if (!tools.has("desk_confirm") || !p || !p.works) return el("div", { class: "muted", text: "Whoever may lock this problem's tests can send the change back with it, once signed in." });
  const s = sending;
  if (!s || s.card !== t.card) return el("div", {}, el("button", { class: "btn", type: "button", text: "Send it back with this test…", disabled: !!(s && s.busy), onclick: async () => {
    const now = sending = { card: t.card, view: null, opened: new Set(), shown: "", busy: false, error: "" };
    sent = null; render();
    try { now.view = await call("desk_card", { card: t.card }); } catch (e) { now.error = e.message; }
    render();
  } }));
  const cancel = el("button", { class: "btn", type: "button", disabled: s.busy, text: "Cancel", onclick: () => { sending = null; render(); } });
  const failed = s.error ? el("div", { class: "banner err", role: "alert", text: s.error }) : null;
  if (!s.view) return el("div", { class: "refuse" }, failed || el("p", { class: "muted", text: "Reading the test…" }), el("div", { class: "chips" }, cancel));
  const files = s.view.files || [], left = files.filter((f) => !s.opened.has(f.opened)).length, shown = files.find((f) => f.opened === s.shown);
  // The files with the tests that fail come first.
  const names = (t.tests || []).flatMap((x) => x.tests || []), has = (f) => names.some((n) => f.content.includes(`func ${n.split("/")[0]}(`));
  const go = el("button", { class: "btn bad", type: "button", disabled: s.busy || left > 0 || s.view.yours, text: s.busy ? "Sending it back…" : left ? `Open ${left} more file${left === 1 ? "" : "s"} first` : "Lock the test and send it back", onclick: async () => {
    s.busy = true; s.error = ""; render();
    try {
      const done = await call("desk_confirm", { problem, cards: [{ card: s.card, cardHash: s.view.hash, opened: [...s.opened] }] });
      sent = { title: c.title || c.task, down: (done.turnedDown || [])[0], pull: c.pull }; sending = null;
      await load();
    } catch (e) { s.error = e.message; s.busy = false; }
    render();
  } });
  return el("div", { class: "refuse" },
    el("p", { text: "This makes the test one of the task's own and turns this change down, for the reason above. The task goes back to the agents, and the next change has to pass the test too. It can't be taken back." }),
    s.view.yours ? el("p", { class: "muted", text: "You wrote this test, so someone else has to lock it." }) : null,
    el("div", { class: "files", role: "group", "aria-label": "Test files" }, [...files.filter(has), ...files.filter((f) => !has(f))].map((f) => el("button", {
      class: "file" + (s.opened.has(f.opened) ? " seen" : ""), type: "button", "aria-pressed": shown === f ? "true" : "false",
      text: (s.opened.has(f.opened) ? "✓ " : "○ ") + f.path + (has(f) ? " (fails)" : ""),
      onclick: () => { s.opened.add(f.opened); s.shown = shown === f ? "" : f.opened; render(); } }))),
    shown ? el("pre", { class: "code", tabindex: "0", "aria-label": shown.path, text: shown.content }) : null,
    failed, el("div", { class: "chips" }, go, cancel));
}

// sentNote says what became of the change that was sent back.
function sentNote() {
  if (!sent) return null;
  return el("div", { class: "banner ok", role: "status" }, sent.down
    ? [`"${sent.title}" is turned down, and its task is back with the agents.`, ...(stillOpen(sent.down.patch || sent.pull) || [])]
    : `The test is locked for "${sent.title}". The change had stopped counting already, so nothing else happened.`);
}

// wholeBox says which item a change is only a part of, so that nobody takes a part
// for all of what was asked for. The outermost item comes first.
function wholeBox(c) {
  return (c.whole || []).map((w) => {
    const l = w.parts || [], left = l.filter((p) => !p.this && !p.done).length;
    return el("div", { class: "fact" }, el("div", {}, el("b", { text: "Only a part of " }), el("a", { href: mapHref(w.task), text: w.title || w.task }), left ? `. ${left === 1 ? "One other part isn't" : left + " other parts aren't"} done yet.` : ". All the other parts are done."),
      w.wants ? el("div", { class: "words", text: w.wants }) : null,
      el("ol", { class: "parts" }, l.map((p) => el("li", {}, p.title || p.task, el("span", { class: "muted", text: p.this ? " (this change)" : p.done ? " ✓ done" : "" })))));
  });
}

// touchesBox names what a change touches where a mistake does the most harm, by its
// paths alone, with the files to open.
const touches = (c) => (c.touches || []).length > 0;
function touchesBox(c) {
  return touches(c) ? el("div", { class: "banner warn" }, el("b", { text: "Look at this one yourself." }), c.touches.map((t) => {
    const files = t.files || [];
    return el("div", { class: "said" }, `It changes ${t.words || t.area}`, files.length ? ": " : ".",
      files.flatMap((f, i) => [i ? ", " : "", el("code", { text: f })]), t.more ? ` and ${t.more} more` : "", t.what ? el("div", { text: t.what }) : null);
  })) : null;
}

// dropsBox names the repository's own tests that go away with a change, and why. What
// they checked is no longer checked, so whoever approves sees it without opening anything.
function dropsBox(c) {
  const files = (c.drops || []).filter((d) => (d.tests || []).length), n = files.reduce((sum, d) => sum + d.tests.length, 0);
  return n ? el("div", { class: "banner warn" }, el("b", { text: n === 1 ? "A test of the repository goes away with it." : `${n} tests of the repository go away with it.` }),
    files.map((d) => el("div", { class: "said" }, el("code", { text: d.tests.join(", ") }), " in ", el("code", { text: d.path }), d.why ? `: ${d.why}` : ""))) : null;
}

// demoLine leads to where a change's demo plays, and says what came of it there.
const isNew = (c) => !c.hold && (!got.branch || c.onBranch);
const demoHref = (task) => "../demo/?" + new URLSearchParams({ problem, ...(task ? { task } : {}) });
function demoLine(c) {
  const a = c.answer, link = isNew(c) && c.demo ? el("a", { href: demoHref(c.task), text: "Play its demo" }) : null;
  if (!a) return link;
  return el("div", { class: "banner " + (a.fits ? "ok" : "warn") }, el("b", { text: `${begin(personName(a.by))} saw its demo ${ago(a.at)} and said ${a.fits ? "yes, that's it" : "not quite"}. ` }),
    a.says ? el("div", { class: "said", text: a.says }) : null, a.item ? el("a", { href: mapHref(a.item), text: "What is missing is an item of its own" }) : null, a.item ? " " : null, link);
}

// demosBox is the way to all the demos, for whoever would rather watch than read.
function demosBox() {
  const n = got.changes.filter(isNew).length, shows = got.changes.some((c) => isNew(c) && c.demo);
  return shows ? el("section", { class: "card request" }, el("a", { class: "btn pri", href: demoHref(), text: n === 1 ? "Watch what is new" : `Watch what is new, ${n} changes` }),
    el("span", { class: "muted", text: "Each shows what it was like before and what it is like now." + (got.canAnswer ? " Say of each whether that is what you meant." : "") })) : null;
}

function changeCard(c) {
  const needs = c.needs || [], open = unfolded.has(c.task), look = (c.readFirst || []).length + (c.gap ? 1 : 0);
  return el("section", { class: "card change", id: (c.hold ? "look-" : "change-") + c.task },
    el("div", { class: "cardhead" }, pickBox(c), el("div", { class: "grow" }, el("h2", { text: c.title || c.task }),
      el("span", { class: "muted", text: [`by ${maker(c.by)}`, c.by.model, c.passedAt ? (ownReleases() ? "finished " : "passed ") + ago(c.passedAt) : ""].filter(Boolean).join(" · ") })),
      el("div", { class: "chips" }, c.area ? el("span", { class: "chip", text: c.area }) : null,
        c.hold ? el("span", { class: "chip warn", text: c.hold.fault ? "held: proven fault" : "waits for a look" }) : !got.branch ? null : c.onBranch ? el("span", { class: "chip ok", text: "on " + got.branch }) : ownReleases() ? null : el("span", { class: "chip warn", text: `on its way to ${got.branch}` }))),
    c.hold ? el("p", { class: "muted", text: holdLine(c) }) : null,
    c.admitted && !c.approved ? el("p", { class: "muted", text: `${proven(c.readings).some((r) => r.letsIn) ? "It was held for a proven fault." : "A member made it."} ${begin(personName(c.admitted.by))} let it on ${branchName()} ${ago(c.admitted.at)}.` }) : null,
    takenBackBox(c),
    approvedBox(c),
    c.says || c.objective ? el("p", { text: c.says || c.objective }) : null,
    wantsNote(c),
    wholeBox(c),
    lookBox(c),
    readingsBox(c),
    demoBox(c),
    demoLine(c),
    touchesBox(c),
    dropsBox(c),
    (c.doneWhen || []).length ? el("div", {}, el("b", { text: "What it makes true" }), el("ul", {}, c.doneWhen.map((d) => el("li", { text: d })))) : null,
    needs.length ? el("div", { class: "banner info", text: `It can only go out together with ${needs.map((t) => `"${titleOf(t)}"`).join(" and ")}.` }) : null,
    ownReleases() ? null : el("details", { open, ontoggle: (e) => { if (e.target.open) unfolded.add(c.task); else unfolded.delete(c.task); } },
      el("summary", { text: "How it was checked" + (look ? ", and where to look first" : "") }), checksOf(c)),
    c.hold ? admitBox(c) : backBox(c),
    changeId(c.pull) && !(c.hold && mayAdmit()) ? changeLink(c.pull, "", "card") : null,
    el("div", { class: "links" }, changeId(c.pull) ? null : safeLink(c.pull, "Open its pull request"), el("a", { href: mapHref(c.task), text: c.hold ? "Its tries on the map" : ownReleases() ? "On the map" : "Its tries, and turning it down" })));
}

function standing() {
  const n = got.changes.length, b = got.branch, off = b ? got.changes.filter((c) => !c.onBranch).length : 0;
  const one = n === 1 ? "One change has" : `${n} changes have`;
  if (!n) return "Nothing waits for a release.";
  if (!b) return `${one} passed and ${n === 1 ? "waits" : "wait"} for a person to merge ${n === 1 ? "its pull request" : "their pull requests"}.`;
  if (got.releases) {
    const yes = got.changes.filter((c) => c.approved).length;
    return `${one} passed and ${n === 1 ? "isn't" : "aren't"} on the main branch yet. ` + (yes === n ? `${n === 1 ? "It is" : "All of them are"} approved.` : yes ? `${yes} of them ${yes === 1 ? "is" : "are"} approved, and the rest ${n - yes === 1 ? "waits" : "wait"} for the owner's yes.` : `${n === 1 ? "It waits" : "They wait"} for the owner's yes.`);
  }
  return `${one} passed and ${n === 1 ? "isn't" : "aren't"} on the main branch yet. ` + (off ? `${n - off} of them ${n - off === 1 ? "is" : "are"} on ${b}, where the next release starts from.` : `The next release can bring ${n === 1 ? "it" : "them all"} from ${b}.`);
}

// requestBox leads to the pull request that releases what is on the branch.
// GitHub shows the open one, or a new one filled in: the desk can't tell which.
function requestBox() {
  if (got.releases) return null; // the owner approves on this page instead
  const n = got.changes.filter((c) => c.onBranch).length, link = got.request ? safeLink(got.request, "Open the release on GitHub") : null;
  if (!n || !link || link.tagName !== "A") return null;
  link.className = "btn pri";
  return el("section", { class: "card request" }, link,
    el("span", { class: "muted", text: `One pull request brings ${n === 1 ? "the change" : `all ${n} changes`} on ${got.branch} to the main branch. Merging it is the release, and only someone with write access to the repository can do that.` }));
}

// objections names the changes that an agent objects to, at the top, so that
// nobody releases them without knowing.
function objections() {
  const all = got.changes.filter(objected), faulty = all.filter((c) => proven(c.readings).length), list = all.filter((c) => !faulty.includes(c)), n = faulty.length;
  return [n ? el("div", { class: "banner err" }, el("b", { text: `${n === 1 ? "One change has" : n + " changes have"} a proven fault that nobody has judged. ` }), "An agent read the change and brought a test that fails on it. That doesn't stop a release: a person decides.",
    faulty.flatMap((c) => proven(c.readings).map((r) => el("div", { class: "words" }, el("a", { href: "#change-" + c.task, text: c.title || c.task }), ": ", faultIn(r.says), r.test.detail ? el("div", { class: "muted", text: "What the checker saw: " + named(withoutIds(r.test.detail)) }) : null)))) : null,
  list.length ? el("div", { class: "banner err" }, el("b", { text: "Look at " + (list.length === 1 ? "this one" : "these") + " first. " }),
    `An agent that read ${list.length === 1 ? "it" : "them"} objects to ${list.map((c) => `"${titleOf(c.task)}"`).join(" and ")}. ${list.length === 1 ? "Its card says" : "Their cards say"} why. That doesn't stop a release: a person decides.`) : null];
}

// lookFirst names the changes that touch something where a mistake does the most harm,
// so that they stand out among many. One that is approved was looked at.
function lookFirst() {
  const list = got.changes.filter((c) => touches(c) && !c.approved), one = list.length === 1;
  return list.length ? el("div", { class: "banner warn" }, el("b", { text: `Look at ${list.map((c) => `"${titleOf(c.task)}"`).join(" and ")} for yourself. ` }),
    `${one ? "It changes" : "They change"} something where a mistake does the most harm. ${one ? "Its card names" : "Their cards name"} the files.`) : null;
}

function lastLine() {
  const l = got.last;
  if (!l) return null;
  const n = (l.tasks || []).length;
  return el("p", { class: "muted" }, `The last release went out ${ago(l.at)} with ${n === 1 ? "one change" : n + " changes"}: `,
    (l.tasks || []).flatMap((t, i) => [i ? ", " : "", el("a", { href: mapHref(t), text: t })]), ".");
}

function render() { redraw(draw); if (got) goToAsked(); }

function draw() {
  renderWho();
  const q = problem ? "?problem=" + encodeURIComponent(problem) : "";
  for (const [id, to] of [["tomap", "problems"], ["toprogress", "progress"], ["tolocks", "locks"]]) tab(id).href = `../${to}/${q}`;
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); got = null; sending = sent = null; resetApproving(); resetAdmit(); unfolded.clear(); load().then(() => { render(); followFeed(); }); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const title = (problems.find((p) => p.id === problem) || {}).title || problem;
  document.getElementById("main").replaceChildren(...[
    ownReleases() ? null : el("div", {}, el("span", { class: "muted", text: title }), " ", pick),
    el("h1", { text: ownReleases() ? "What is new on beta" : "What a release would bring" }),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Finished work shows here") : null,
    problem && !got && !error && !tools.has("desk_changes") ? el("div", { class: "banner info", text: "This desk doesn't list finished work yet." }) : null,
    got && ownReleases() ? projectPart() : got ? [el("p", { class: "intro", text: standing() }), lastLine(), sentNote(), ...waitingPart(), demosBox(), objections(), lookFirst(), requestBox(), got.changes.map(changeCard), approveBar()] : null,
  ].flat(3).filter((x) => x != null && x !== false));
}

async function load() {
  try {
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem || !tools.has("desk_changes")) { error = ""; return; }
    const asked = problem, r = await call("desk_changes", { problem });
    if (asked !== problem) return; // another was picked meanwhile
    if (ownReleases()) await loadLine();
    got = r; checkPicks(); checkDeciding(); error = ""; lastRead = Date.now();
  } catch (e) { error = e.message; }
}

let reading = false, again = false;
async function reread() {
  if (reading) { again = true; return; }
  reading = true;
  // Drawing the page again would take the reader's place in it, so only for
  // something new.
  const seen = () => JSON.stringify([{ ...got, at: "", readAt: "" }, line, error, problem]);
  do { again = false; const was = seen(); await load(); if (seen() !== was) render(); } while (again);
  reading = false;
}

// onFeed reads the changes again when a task or the branch moved.
function onFeed(f) {
  const now = JSON.stringify([f.tasks, f.branch]);
  if (heardFeed && now !== heardFeed) { reread(); setTimeout(reread, 4000); } // what the desk reads can trail the feed
  heardFeed = now;
}

function followFeed() {
  const want = document.visibilityState === "visible" ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want; live = false; heardFeed = "";
  if (want) stopFeed = follow("v1/listen?" + new URLSearchParams({ doc: "feeds/" + want }), onFeed, (on) => { live = !!on; });
}

page.signedIn = () => "Signed in.";

addEventListener("DOMContentLoaded", async () => {
  page.start = async () => { problems = []; problem = ""; got = null; sending = sent = null; resetApproving(); resetAdmit(); error = ""; await load(); render(); followFeed(); };
  await loadConfig();
  await page.start();
  setInterval(() => { if (document.visibilityState === "visible" && Date.now() - lastRead > (live ? 60000 : 15000)) reread(); }, 5000);
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") reread(); followFeed(); });
});
