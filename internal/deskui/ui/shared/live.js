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

// checkerLine says in words what the checker is on, from the feed's
// checking, with a bar for a card, whose number of runs is known.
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
