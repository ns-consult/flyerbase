// The console's pages draw parts of themselves again every few seconds, which replaces
// the buttons and links in them. A browser clicks only what is still there when the mouse
// button or the finger comes up, so such a redraw waits while something is pressed, and
// keeps the focus. The desk's pages do the same (internal/deskui/ui/shared/live.js).
"use strict";

let held = false, lifted = 0, waiting = [];

// letGo resolves once nothing is pressed: at once, or right after the click.
function letGo() { return held ? new Promise((done) => waiting.push(done)) : Promise.resolve(); }

function release() {
  clearTimeout(lifted);
  held = false;
  setTimeout(() => { if (!held) { const all = waiting; waiting = []; all.forEach((done) => done()); } });
}
// On a phone the click comes a moment later, in a task of its own.
const lift = () => { clearTimeout(lifted); lifted = setTimeout(release, 60); };
const press = () => { clearTimeout(lifted); held = true; };

// A list opens over the page and may never tell that it was let go.
addEventListener("pointerdown", (e) => { if (e.button === 0 && !e.target.closest("select, option")) press(); else release(); }, true);
addEventListener("pointerup", lift, true);
addEventListener("click", release, true);
for (const kind of ["pointercancel", "dragend"]) addEventListener(kind, release, true);
addEventListener("blur", release);
// The space bar presses a button until it comes up.
addEventListener("keydown", (e) => { if (e.key === " " && e.target.localName === "button") press(); }, true);
addEventListener("keyup", (e) => { if (e.key === " " && held) lift(); }, true);

// focusName tells one button or link from the others, also after a redraw: by its
// data-keep, or by its words and the heading of what it is in.
function focusName(e) {
  if (!e || !e.matches("button, a")) return "";
  if (e.dataset.keep) return e.dataset.keep;
  let box = e.parentElement, head = null;
  while (box && box.id !== "main" && !(head = box.querySelector("h2, h3, h4, b"))) box = box.parentElement;
  return JSON.stringify([e.getAttribute("aria-label") || e.textContent, head ? head.textContent : ""]);
}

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

// keepFocus runs draw, and puts the keyboard back where it was if that is still there
// and there is only one.
function keepFocus(draw) {
  const at = document.activeElement, name = focusName(at), visible = at && at.matches(":focus-visible");
  calm(draw);
  if (!name || at.isConnected) return;
  const same = [...document.querySelectorAll(at.localName)].filter((e) => focusName(e) === name);
  if (same.length === 1 && !same[0].disabled) same[0].focus({ preventScroll: true, focusVisible: visible });
}
