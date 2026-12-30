// Plays what a change's locked demo test printed, before the change and with it, as
// somebody would see it in a terminal: commands are typed, answers come line by line.
// What plays is kept here and not in the page, which draws itself again at any time.
// Uses el from ../shared/common.js.
"use strict";

const TYPE = 22, TYPED = 900, LINE = 70, QUICK = 25, READ = 1100, TURN = 1500, LOOK = 2600; // milliseconds
const still = () => matchMedia("(prefers-reduced-motion: reduce)").matches;

// stepsOf cuts a printout into steps: how long to wait first, a line, and whether it is
// typed. A person reads an answer before the next command comes.
function stepsOf(printed, lines) {
  const isTyped = (l) => /^(\$|>) \S/.test(l);
  return printed.split("\n").map((text, i, all) => {
    const typed = isTyped(text), answer = i > 0 && isTyped(all[i - 1]);
    const told = (lines || [])[i] || {}, seen = i > 0 && (lines || [])[i - 1];
    if (seen && seen.look) return { text, typed, ...told, wait: LOOK };
    return { text, typed, ...told, wait: i === 0 ? 0 : typed || /^# /.test(text) ? READ : answer ? 350 : LINE };
  });
}

// newPlayer plays the sides of a demo in turn. Its node stays the same for as long as the
// change is on the page. A side that has nothing to play says so in words.
function newPlayer(demo) {
  const st = demo.story, picked = (lines, s) => lines && lines.length ? { result: "pass", printed: lines.map((l) => l.line).join("\n") } : s;
  const sides = (st ? [["Before", picked(st.before, demo.before), st.before], ["Now", picked(st.after, demo.after), st.after]] : [["Before", demo.before], ["Now", demo.after]])
    .filter(([, s]) => s).map(([name, s, lines]) => ({ name, shown: s, steps: s.printed ? stepsOf(s.printed, lines) : [] }));
  const p = { side: 0, step: 0, typed: 0, on: false, timer: 0 };
  const screen = el("pre", { class: "code screen", tabindex: "0" }), tabs = el("div", { class: "sidetabs", role: "group", "aria-label": "Before and now" });
  // As high as the longer side, so that nothing below it moves while it plays. A phone's line has some 45 characters.
  const rows = Math.max(...sides.map((s) => s.steps.reduce((n, x) => n + Math.max(1, Math.ceil(x.text.length / (innerWidth < 600 ? 45 : 95))) + (x.look ? 1 + Math.ceil(x.look.length / (innerWidth < 600 ? 40 : 85)) : 0), whyEmpty(s.shown) ? 2 : 0)));
  screen.style.setProperty("--rows", Math.max(4, rows));
  const toggle = el("button", { class: "btn", type: "button", onclick: () => { if (atEnd()) start(0); else if (p.on) pause(); else play(); } });
  const skip = el("button", { class: "btn", type: "button", text: "Show it all", onclick: showAll });
  const node = el("div", { class: "player" }, tabs, screen, el("div", { class: "chips" }, toggle, skip));

  const now = () => sides[p.side];
  const sideDone = () => p.step >= now().steps.length;
  const atEnd = () => p.side === sides.length - 1 && sideDone();

  function paint() {
    const s = now(), rows = s.steps.slice(0, p.step + (p.typed ? 1 : 0));
    tabs.replaceChildren(...sides.map((x, i) => el("button", { type: "button", "aria-pressed": i === p.side ? "true" : "false", text: x.name, onclick: () => start(i) })));
    screen.setAttribute("aria-label", s.name);
    screen.replaceChildren(...rows.flatMap((x, i) => {
      const cls = "line" + (x.typed ? " typed" : /^# /.test(x.text) ? " told" : "");
      if (i === p.step) return [el("span", { class: cls, text: x.text.slice(0, p.typed) + "▌\n" })];
      const from = x.mark ? x.text.indexOf(x.mark) : -1;
      const line = from < 0 ? el("span", { class: cls, text: x.text + "\n" }) : el("span", { class: cls }, x.text.slice(0, from), el("mark", { text: x.mark }), x.text.slice(from + x.mark.length) + "\n");
      return x.look ? [line, el("span", { class: "line look", text: x.look + "\n" })] : [line];
    }),
      sideDone() && s.shown.cut ? el("span", { class: "line", text: "…\n" }) : "",
      sideDone() && whyEmpty(s.shown) ? el("span", { class: "line told", text: whyEmpty(s.shown) }) : "");
    screen.scrollTop = screen.scrollHeight;
    toggle.textContent = atEnd() ? "Play it again" : p.on ? "Pause" : "Play";
    skip.disabled = atEnd();
  }

  function next() {
    const x = now().steps[p.step];
    if (!x) {
      if (atEnd()) { p.on = false; paint(); return; }
      p.side++; p.step = 0; p.typed = 0; paint(); plan();
      return;
    }
    if (x.typed && p.typed < x.text.length) p.typed += Math.max(1, Math.ceil(x.text.length * TYPE / TYPED));
    if (!x.typed || p.typed >= x.text.length) { p.step++; p.typed = 0; }
    paint();
    plan();
  }

  const lookedAt = () => { const x = now().steps[p.step - 1]; return x && x.look; };

  // plan sets when the next step comes.
  function plan() {
    clearTimeout(p.timer);
    if (!p.on) return;
    const x = now().steps[p.step];
    p.timer = setTimeout(next, x ? (p.typed ? TYPE : x.wait === LOOK ? LOOK : x.wait === LINE && p.side < sides.length - 1 ? QUICK : x.wait) : atEnd() ? 0 : lookedAt() ? LOOK : TURN);
  }

  function play() { p.on = true; paint(); plan(); }
  function pause() { p.on = false; clearTimeout(p.timer); paint(); }
  function start(i) { p.side = i; p.step = p.typed = 0; if (still()) showSide(); else play(); }
  function showSide() { p.step = now().steps.length; p.typed = 0; pause(); }
  function showAll() { p.side = sides.length - 1; showSide(); }

  if (still()) showAll(); else play();
  return { node, stop: () => clearTimeout(p.timer), pause };
}
