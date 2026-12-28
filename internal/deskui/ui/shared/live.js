// The live feed: what the desk streams as a problem's tasks move
// (docs/problems.md, "The live feed"), in the realtime gateway's protocol.
"use strict";

// The gateway says something every 15 seconds, so one this quiet is gone.
const QUIET = 45000;
const wait = (ms) => new Promise((done) => setTimeout(done, ms));

// follow reads the feed at path until stop() and connects again when it
// ends. onFeed gets the whole feed, at first and after each move; onLive
// whether it is connected, or null once it gives up, where there is no feed
// to read.
// EventSource can't send the reader's token, so it reads with fetch.
function follow(path, onFeed, onLive) {
  let stopped = false, ctl = null;
  const run = async () => {
    let fails = 0, refreshed = false, gone = false;
    while (!stopped) {
      ctl = new AbortController();
      let timer = 0;
      const heard = () => { clearTimeout(timer); timer = setTimeout(() => ctl.abort(), QUIET); };
      try {
        const tok = sessionStorage.getItem(TOKEN);
        heard();
        const res = await fetch(new URL("../" + path, location.href), { signal: ctl.signal, headers: { Accept: "text/event-stream", ...(tok ? { Authorization: "Bearer " + tok } : {}) } });
        if (res.status === 401 && tok && !refreshed) {
          refreshed = true;
          if (await refresh()) continue;
        }
        if ([400, 401, 403, 404].includes(res.status)) { gone = true; return; }
        if (!res.ok) throw new Error(`The live feed answered ${res.status}.`);
        await events(res.body, (kind, data) => {
          heard();
          if (stopped || (kind !== "snapshot" && kind !== "change" && kind !== "sync")) return;
          fails = 0; refreshed = false;
          onLive(true);
          const doc = kind === "snapshot" ? (data.documents || [])[0] : kind === "change" ? data : null;
          if (doc && doc.data) onFeed(doc.data);
        });
      } catch { /* cut off: connect again below */ }
      finally { clearTimeout(timer); ctl.abort(); if (!stopped) onLive(gone ? null : false); }
      // A stream that ends well comes back at once; one that keeps failing
      // waits longer each time, and not in step with every other page.
      if (!stopped) await wait(Math.min(60000, 1000 * 2 ** fails++) * (0.5 + Math.random()));
    }
  };
  run();
  return () => { stopped = true; if (ctl) ctl.abort(); };
}

// events calls on(kind, data) for each server-sent event in a body.
async function events(body, on) {
  const reader = body.pipeThrough(new TextDecoderStream()).getReader();
  let rest = "";
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return;
    const blocks = (rest + value).split("\n\n");
    rest = blocks.pop();
    for (const b of blocks) {
      let kind = "message"; const data = [];
      for (const line of b.split("\n")) {
        if (line.startsWith("event:")) kind = line.slice(6).trim();
        else if (line.startsWith("data:")) data.push(line.slice(5));
      }
      if (data.length) on(kind, JSON.parse(data.join("\n")));
    }
  }
}

// checkerOn is all that the checker is on, from the feed or the desk: it tries the tests
// of more than one item at once. An older feed names only the one it told of last.
const checkerOn = (x) => x.checks && x.checks.length ? x.checks : x.checking ? [x.checking] : [];
const checkOf = (x, task) => checkerOn(x).find((c) => c.task === task);

// checkerLine says in words one thing that the checker is on, from the feed's
// checks, with a bar for a card, whose number of runs is known.
const STUCK = 5 * 60000; // a card's run takes half a minute
function checkerLine(c, title) {
  if (!c) return null;
  const runs = c.for === "card" && c.steps > 0, still = Date.now() - new Date(c.at);
  const bar = runs ? el("div", { class: "runbar", role: "img", "aria-label": `run ${c.step} of ${c.steps}` }, el("span", {})) : null;
  if (bar) bar.firstChild.style.width = Math.min(100, (100 * (c.step - 0.5)) / c.steps) + "%";
  return el("div", { class: "checker" },
    el("div", { class: "waiting" }, el("span", { class: "dot s-checking", "aria-hidden": "true" }),
      el("span", {}, c.for === "card" ? "The checker is trying the tests of " : "The checker is checking a hand-in for ", el("b", { text: title }),
        el("span", { class: "muted", text: (runs ? ` · run ${c.step} of ${c.steps}` : "") + ` · started ${ago(c.since)}` }))),
    bar,
    runs && still > STUCK ? el("span", { class: "hint", text: `It hasn't got further since ${ago(c.at)}, so it may have stopped.` }) : null);
}

// A live page draws itself again at any time. That replaces every button on it, so it
// waits while one is pressed: the press would be lost, since a browser clicks only what
// is still there when the mouse button or the finger comes up.
let held = false, owed = null, lifted = 0;

// calm runs draw without a flicker. New elements start their animations anew, so what
// stood there before would fade in again at every redraw, and what beats would start over.
function calm(draw) {
  const kind = (e) => e.localName + "." + e.getAttribute("class"), before = new Set([...document.querySelectorAll("[class]")].map(kind));
  draw();
  for (const a of document.getAnimations()) {
    if (!a.animationName || !a.effect) continue;
    if (a.effect.getTiming().iterations === Infinity) a.startTime = 0; // all in one beat, whenever drawn
    else if (a.animationName === "enter" && before.has(kind(a.effect.target))) a.finish();
  }
}

// redraw draws the page again now, or as soon as what is pressed is let go.
function redraw(draw) {
  if (held) { owed = draw; return; }
  owed = null;
  const at = document.activeElement, name = focusName(at), visible = at && at.matches(":focus-visible");
  const from = name && at.selectionStart, to = name && at.selectionEnd;
  calm(draw);
  if (!name || at.isConnected) return;
  // The keyboard goes on where it was, if that is still there and there is only one.
  const same = [...document.querySelectorAll(at.localName)].filter((e) => focusName(e) === name);
  if (same.length !== 1 || same[0].disabled) return;
  same[0].focus({ preventScroll: true, focusVisible: visible });
  if (typeof from === "number") same[0].setSelectionRange(from, to);
}

// focusName tells one button, link or box from the others, also after a redraw: by its
// words, and by the heading of what it is in.
function focusName(e) {
  if (!e || !e.matches("button, a, input, textarea, select")) return "";
  const d = e.dataset;
  if (d.keep || d.task) return JSON.stringify([d.keep, d.task]);
  let box = e.parentElement, head = null;
  while (box && box.id !== "main" && !(head = box.querySelector("h2, h3, h4, b"))) box = box.parentElement;
  return JSON.stringify([d.copy || e.getAttribute("aria-label") || e.placeholder || e.textContent, head ? head.textContent : ""]);
}

// letGo draws what waited, unless someone types where a redraw would disturb it.
function letGo() {
  clearTimeout(lifted);
  held = false;
  setTimeout(() => { if (!held && owed && !(page.typing && page.typing())) redraw(owed); });
}
// A list opens over the page and may never tell that it was let go.
addEventListener("pointerdown", (e) => { clearTimeout(lifted); held = e.button === 0 && !e.target.closest("select, option"); }, true);
// The click comes a moment after this, on a phone in a task of its own.
const lift = () => { clearTimeout(lifted); lifted = setTimeout(letGo, 60); };
addEventListener("pointerup", lift, true);
// What a click does may draw at once, and needs the page as it is then.
addEventListener("click", letGo, true);
for (const kind of ["pointercancel", "dragend", "blur"]) addEventListener(kind, (e) => { if (kind !== "blur" || e.target === window) letGo(); }, true);
// The space bar presses a button until it comes up.
addEventListener("keydown", (e) => { if (e.key === " " && e.target.localName === "button") { clearTimeout(lifted); held = true; } }, true);
addEventListener("keyup", (e) => { if (e.key === " " && held) lift(); }, true);
// What waited for someone who typed.
addEventListener("focusout", () => { if (owed && !held) letGo(); });
