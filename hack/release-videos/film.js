// How a release's film looks, and when: draw(film, part, t) is what is on screen t seconds
// into a part. It knows no time but that, so a frame is the same whenever it is drawn.
// film.html shows it, render.js records it, and film.test.js tests it without a browser.
"use strict";

const PROBLEM = 4.6, FIRST = 1.2, LOOK = 3, BARE = 4, END = 3; // seconds
const HEAD = 4, LAST = 3, NAMED = 27;

const esc = (x) => String(x).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const clamp = (x) => Math.max(0, Math.min(1, x));
const ease = (x) => 1 - Math.pow(1 - clamp(x), 3);
const cut = (x, most) => [...x].length > most ? [...x].slice(0, most - 1).join("").trimEnd() + "…" : x;
const isTyped = (l) => /^(\$|>) \S/.test(l);

// sizeOf is how large sentences are that stand by themselves, so that the longest ones, of
// 300 characters, are there as a whole.
const sizeOf = (x) => x.length > 200 ? 54 : x.length > 130 ? 66 : 80;

// at fades something in from t0 and out until t1.
function at(t, t0, t1 = 1e9) {
  const i = ease((t - t0) / 0.45), o = 1 - clamp((t - t1 + 0.3) / 0.3);
  return `opacity:${Math.min(i, o).toFixed(3)};transform:translateY(${((1 - i) * 18).toFixed(2)}px)`;
}
const box = (cls, style, html) => `<div class="a ${cls}" style="${style}">${html}</div>`;

// filmOf is what there is to show of a release, from the desk's answer to desk_changes with
// "released": the changes that bring a story, and the names of the others.
function filmOf(answer) {
  const last = answer.last || {}, changes = last.changes || [];
  const stories = changes.filter((c) => c.demo && c.demo.story).map((c) => {
    const s = c.demo.story, reads = c.readings || [];
    return { task: c.task, title: c.title || c.task, problem: s.problem, before: s.before || [], after: s.after,
      says: (c.says || c.demo.watch).replaceAll("`", ""), read: reads.length > 0 && reads.every((r) => !r.objects) };
  });
  const told = new Set(stories.map((s) => s.task));
  return { commit: last.commit || "", at: last.at || "", name: answer.title || answer.problem, count: changes.length, stories,
    rest: changes.filter((c) => !told.has(c.task)).map((c) => cut(c.title || c.task, 70)) };
}

// sideOf is when each line of a side comes and is looked at, and how long the side takes.
function sideOf(lines) {
  let t = 0.3;
  const shown = lines.map((l) => {
    const typing = isTyped(l.line) ? 0.9 : 0, x = { from: t, typing };
    t += typing ? typing + 0.2 : 0.18;
    return x;
  });
  let on = Math.max(FIRST, t + 0.4);
  const looks = [];
  lines.forEach((l, i) => { if (l.look) { looks.push({ line: i, on, text: l.look, mark: l.mark || l.line }); on += LOOK; } });
  return { shown, looks, takes: looks.length ? on + 1 : on - FIRST + BARE };
}

const timesOf = (x) => ({ before: sideOf(x.before).takes, after: sideOf(x.after).takes });
const lengthOf = (x) => { const t = timesOf(x); return PROBLEM + t.before + t.after + END; };

// screen is a side as in a terminal, with the words that are looked at set apart.
function screen(lines, good, t) {
  const s = sideOf(lines), longest = Math.max(1, ...lines.map((l) => [...l.line].length));
  const size = Math.min(38, Math.floor(1540 / longest / 0.602)); // a letter is 0.6 of its size wide
  const rows = lines.map((l, i) => {
    const { from, typing } = s.shown[i], look = s.looks.find((k) => k.line === i), u = t - from;
    if (typing) {
      const n = Math.floor(clamp(u / typing) * l.line.length);
      if (u < typing) return `<div class="ln cmd">${esc(l.line.slice(0, n))}${u > 0 ? "▌" : "&nbsp;"}</div>`;
    }
    let text = esc(l.line);
    if (look) {
      const lit = ease((t - look.on) / 0.35), k = l.line.indexOf(look.mark);
      text = esc(l.line.slice(0, k)) + `<mark style="background:rgba(${good ? "110,231,160" : "255,138,128"},${(0.3 * lit).toFixed(3)})">${esc(look.mark)}</mark>` + esc(l.line.slice(k + look.mark.length));
    }
    return `<div class="ln${typing ? " cmd" : ""}" style="opacity:${typing ? 1 : clamp(u / 0.15).toFixed(3)}">${text}</div>`;
  });
  if (!lines.length) rows.push(`<div class="ln none" style="${at(t, 0.3)}">There was no way to do it.</div>`);
  const looks = s.looks.map((k, i) => {
    const until = i + 1 < s.looks.length ? s.looks[i + 1].on : 1e9;
    return t < k.on || t > until ? "" : box("look", at(t, k.on, until), esc(k.text));
  });
  return box("term", `font-size:${size}px`, rows.join("")) + looks.join("");
}

function story(x, t) {
  const { before, after } = timesOf(x), top = box("k", "", esc(x.title));
  const foot = box("foot", "", "Printed by its locked test, on the code before and with the change.");
  if (t < PROBLEM) {
    const said = x.problem.map((p, i) => `<div style="${i ? "margin-top:44px;color:#9fb0d0;" : ""}${at(t, 0.15 + i * 1.5, PROBLEM)}">${esc(p)}</div>`);
    return top + box("big", `top:${sizeOf(x.problem.join(" ")) < 80 ? 280 : 320}px;font-size:${sizeOf(x.problem.join(" "))}px`, said.join(""));
  }
  if (t < PROBLEM + before) return top + box("tag red", "", "Before") + screen(x.before, false, t - PROBLEM) + foot;
  if (t < PROBLEM + before + after) return top + box("tag green", "", "Now") + screen(x.after, true, t - PROBLEM - before) + foot;
  const u = t - PROBLEM - before - after;
  return top + box("big", `top:${sizeOf(x.says) < 80 ? 290 : 360}px;font-size:${sizeOf(x.says)}px;` + at(u, 0.1), esc(x.says)) +
    box("foot", at(u, 0.8), "Checked by its locked tests" + (x.read ? ", and read by another agent, which has no objection." : "."));
}

function head(f, t) {
  const day = f.at ? new Date(f.at).toLocaleDateString("en-GB", { day: "numeric", month: "long", year: "numeric", timeZone: "UTC" }) : "";
  return `<img class="a" src="../../docs/assets/brand/logo.png" alt="" style="left:140px;top:140px;width:150px;${at(t, 0)}">` +
    box("big", "top:380px;font-size:130px;" + at(t, 0.15), "What is new") +
    box("big", "top:570px;color:#9fb0d0;font-size:60px;" + at(t, 0.7), esc([f.name, `${f.count} change${f.count === 1 ? "" : "s"}`, day].filter(Boolean).join(" · ")));
}

function rest(f, t) {
  const named = f.rest.slice(0, NAMED), more = f.rest.length - named.length, wide = Math.max(1, Math.ceil(named.length / 9));
  const each = named.length > 1 ? 1.6 / named.length : 0;
  return box("big", "top:110px;font-size:72px;" + at(t, 0.1), f.stories.length ? `And ${f.rest.length} more` : `${f.rest.length} changes`) +
    Array.from({ length: wide }, (_, k) => box("col", `left:${140 + k * 560}px;top:290px;width:${wide === 1 ? 1640 : 520}px`,
      named.slice(k * 9, k * 9 + 9).map((n, i) => `<div style="${at(t, 0.5 + (k * 9 + i) * each)}">${esc(n)}</div>`).join(""))).join("") +
    (more > 0 ? box("foot", at(t, 2.2), `and ${more} more`) : "");
}

const last = (f, t) => box("big", "top:430px;" + at(t, 0.1), "All of it is on the main branch.");

// partsOf names the parts of a film, with the seconds that each takes: those that can be
// watched by themselves are the stories.
const partsOf = (f) => [["head", HEAD], ...f.stories.map((x) => [x.task, lengthOf(x)]), ...(f.rest.length ? [["rest", 5 + Math.min(6, f.rest.length / 4)]] : []), ["last", LAST]];

function draw(f, part, t) {
  const x = f.stories.find((s) => s.task === part);
  return x ? story(x, t) : { head, rest, last }[part](f, t);
}

if (typeof module !== "undefined") module.exports = { filmOf, partsOf, draw, sideOf };
