// Your devices: where a person's own agents are signed in, what each does now and
// took lately, how much it may take a day, and a button that takes one out (docs/problems.md, "Your devices"). It is flyerbase desk
// devices, without a terminal. Uses ../shared/common.js and ../shared/live.js.
"use strict";

const EVERY = 15000;
const LATELY = 24 * 3600000;

// have is what the desk last said, or null. sure is the device whose removal is asked about.
// limiting is the device whose limit is being changed, and typed what stands in its box.
let have = null, sure = "", limiting = "", typed = "", wrong = "", busy = false, done = "", failed = "", timer = 0;

const keyOf = (d) => d.id || "all:" + d.client;
const usedLately = (d) => (d.doing || []).length > 0 || Date.now() - new Date(d.lastUsedAt) < LATELY;
// A Mac ends its name in .local, which says nothing.
const machine = (d) => String(d.machine || "").replace(/\.local$/, "");
const day = (t) => new Date(t).toLocaleDateString(undefined, { day: "numeric", month: "short", year: "numeric" });

// DOES is what an agent does with a task, by the desk's word for it.
const DOES = { working: "Making the change for ", "writing-tests": "Writing the tests of ", attacking: "Attacking the tests of ", reading: "Reading the change for ",
  judging: "Judging an objection to ", "judging-split": "Judging the parts of " };

function doingLine(d, a) {
  return el("div", { class: "waiting" }, el("span", { class: "dot s-leased", "aria-hidden": "true" }),
    el("span", {}, DOES[a.doing] || "At work on ", el("a", { href: "../problems/?problem=" + encodeURIComponent(a.problem), text: a.title || a.task || a.problem }),
      d.shares ? ` (this or your other ${d.client})` : ""));
}

// loses says what happens to what the agent holds, before it is removed.
function loses(d) {
  const held = (d.doing || []).filter((a) => a.holds).map((a) => `“${a.title || a.task}”`);
  const what = held.length > 1 ? held.slice(0, -1).join(", ") + " and " + held[held.length - 1] : held[0];
  if (!held.length) return "It holds no task now.";
  if (d.shares) return `${what} stays with your other ${d.client}, since the desk can't tell the two apart.`;
  return `${what} goes back to the board for another agent, and that doesn't count as a failed try. What it hasn't handed in stays on its machine.`;
}

async function removeDevice(d) {
  if (busy) return;
  busy = true; failed = ""; redraw(render);
  try {
    const r = await call("desk_devices", d.id ? { remove: d.id } : { removeClient: d.client });
    const n = (r.stopped || []).length;
    have = r.devices || []; sure = "";
    done = `${begin(agentName(d.agent))} is signed out.` + (n ? ` ${n === 1 ? "Its task is" : `Its ${n} tasks are`} free for others.` : "");
  } catch (e) { failed = "That didn't work: " + e.message; }
  busy = false;
  redraw(render);
}

const clock = (t) => new Date(t).toLocaleString(undefined, { weekday: "short", hour: "numeric", minute: "2-digit" });

// tokensIn reads a number of tokens as people write it: 2000000, 2,000,000, 500k or 2M.
function tokensIn(s) {
  const m = /^([\d.,\s]+?)\s*([km]?)$/i.exec(s.trim());
  const digits = m ? m[1].replace(/,(?=\d{3}(\D|$))|\s/g, "").replace(",", ".") : "";
  const n = Math.round(Number(digits || NaN) * ({ k: 1e3, m: 1e6 }[m && m[2].toLowerCase()] || 1));
  return n >= 1 && n <= 1e9 ? n : 0;
}

async function setLimit(d, tokens) {
  if (busy) return;
  busy = true; failed = ""; redraw(render);
  try {
    have = (await call("desk_devices", { limitClient: d.client, limit: tokens })).devices || [];
    limiting = "";
    const name = begin(agentName(d.agent));
    done = tokens ? `${name} may take ${tok(tokens)} tokens in any 24 hours.` : `${name} has no limit any more.`;
  } catch (e) { failed = "That didn't work: " + e.message; }
  busy = false;
  redraw(render);
}

// usageBox says what an agent took in the last 24 hours, and of how much.
function usageBox(d) {
  const u = d.usage;
  if (!u) return null;
  const key = keyOf(d), who = d.shares ? `all your ${d.client} together` : "", over = u.limit > 0 && u.took >= u.limit;
  const untold = u.untold ? `${u.untold} piece${u.untold === 1 ? "" : "s"} of work didn't say what ${u.untold === 1 ? "it" : "they"} took, and ${u.untold === 1 ? "isn't" : "aren't"} counted.` : "";
  const bar = el("span", { class: over ? "b-over" : "b-used" });
  bar.style.width = u.limit ? Math.min(100, 100 * u.took / u.limit) + "%" : "0";
  const line = `${tok(u.took)}${u.limit ? " of " + tok(u.limit) : ""} tokens in the last 24 hours` + (who ? ", " + who : "");
  const open = () => { limiting = key; typed = u.limit ? u.limit.toLocaleString("en-US") : ""; wrong = sure = done = failed = ""; redraw(render);
    const box = document.querySelector(".uselimit input"); if (box) box.focus(); };
  const shut = () => { limiting = ""; failed = ""; redraw(render); };
  return el("div", { class: "usage" },
    el("div", { class: "usehead" }, el("span", { text: line }),
      limiting === key ? null : el("button", { class: "btn", type: "button", "data-keep": "limit:" + key, disabled: busy, text: u.limit ? "Change limit" : "Set a limit",
        "aria-label": `${u.limit ? "Change the limit of" : "Set a limit for"} ${agentName(d.agent)}${d.machine ? " on " + machine(d) : ""}`, onclick: open })),
    u.limit ? el("div", { class: "bbar", role: "img", "aria-label": line }, bar) : null,
    over ? el("div", { class: "warnline", text: `At its limit. It finishes what it has, and gets new work ${u.moreAt ? "from " + clock(u.moreAt) + " on" : "some time after that"}.` }) : null,
    untold ? el("div", { class: "muted", text: untold }) : null,
    limiting === key ? el("form", { class: "uselimit", onsubmit: (e) => { e.preventDefault();
      const n = tokensIn(typed);
      wrong = n ? "" : "Type a number of tokens up to 1,000M, such as 500k or 2M.";
      if (!n) { redraw(render); return; }
      setLimit(d, n); } },
      el("label", {}, `Tokens in any 24 hours${who ? ", for " + who : ""}`,
        el("input", { type: "text", "data-keep": "tokens:" + key, autocomplete: "off", placeholder: "Such as 2M", value: typed, disabled: busy, "aria-invalid": wrong ? "true" : null, oninput: (e) => { typed = e.target.value; } })),
      wrong ? el("div", { class: "warnline", role: "alert", text: wrong }) : null,
      el("div", { class: "chips" },
        el("button", { class: "btn pri", type: "submit", "data-keep": "set:" + key, disabled: busy, text: "Set" }),
        u.limit ? el("button", { class: "btn", type: "button", "data-keep": "none:" + key, disabled: busy, text: "No limit", onclick: () => setLimit(d, 0) }) : null,
        el("button", { class: "btn", type: "button", "data-keep": "shut:" + key, disabled: busy, text: "Cancel", onclick: shut })),
      el("div", { class: "muted", text: "At the limit it finishes what it has, and gets no new work until there is room again." })) : null);
}

function deviceCard(d) {
  const key = keyOf(d), name = agentName(d.agent);
  const facts = [d.lastUsedAt ? "Last used " + ago(d.lastUsedAt) : "", d.signedInAt ? "signed in " + day(d.signedInAt) : ""].filter(Boolean).join(" · ");
  return el("section", { class: "card device" },
    el("div", { class: "cardhead" },
      el("div", {}, el("h3", { text: begin(name) + (d.machine ? " on " + machine(d) : "") }), el("span", { class: "muted", text: [d.client, d.model].filter(Boolean).join(" · ") })),
      sure === key ? null : el("button", { class: "btn", type: "button", "data-keep": "remove:" + key, "aria-label": `Remove ${name}${d.machine ? " on " + machine(d) : ""}`, disabled: busy, text: "Remove",
        onclick: () => { sure = key; limiting = ""; done = failed = ""; redraw(render);
          const leave = [...document.querySelectorAll("[data-keep]")].find((b) => b.dataset.keep === "leave:" + key);
          if (leave) leave.focus();
        } })),
    (d.doing || []).map((a) => doingLine(d, a)),
    el("div", { class: "muted", text: facts }),
    usageBox(d),
    d.id ? null : el("div", { class: "muted", text: "It signed in before this list was kept, so its machine isn't known." }),
    sure === key ? el("div", { class: "banner warn", role: "group", "aria-label": "Remove it?" },
      el("p", {}, el("b", { text: `Remove ${name}? ` }), d.id ? "" : `This signs out every ${d.client} of yours, on all machines, because the board doesn't know which one this is. `, loses(d), d.id ? " To bring this device back, sign it in again." : " To bring one back, sign it in again."),
      el("div", { class: "chips" },
        el("button", { class: "btn bad", type: "button", "data-keep": "sure:" + key, disabled: busy, text: busy ? "Removing…" : "Yes, remove it", onclick: () => removeDevice(d) }),
        el("button", { class: "btn", type: "button", "data-keep": "leave:" + key, disabled: busy, text: "Leave it", onclick: () => { sure = ""; redraw(render); } }))) : null);
}

function group(title, list) {
  return list.length ? [el("h2", { text: `${title} (${list.length})` }), ...list.map(deviceCard)] : [];
}

function render() {
  renderWho();
  const main = document.getElementById("main"), head = [el("h1", { text: "Your devices" })];
  if (!sessionStorage.getItem(TOKEN)) {
    const back = encodeURIComponent(location.pathname + location.search);
    main.replaceChildren(...head, el("p", { text: "Sign in to see where your agents are signed in." }),
      config.siteAuth ? el("div", {}, el("a", { class: "btn pri", href: config.siteAuth + "/login?return=" + back, text: "Sign in" })) : "");
    return;
  }
  head.push(el("p", { class: "intro", text: "Everywhere that an agent of yours is signed in to the board. Take out what you no longer use: it is out within seconds. Only you see this list." }));
  if (done) head.push(el("div", { class: "banner ok", role: "status", text: done }));
  if (failed || error) head.push(el("div", { class: "banner err", role: "alert", text: failed || error }));
  if (!tools.has("desk_devices") && have === null) {
    main.replaceChildren(...head, failed || error ? "" : el("p", { class: "muted", text: "This desk doesn't list devices yet." }));
    return;
  }
  const list = have || [];
  main.replaceChildren(...head, ...group("Used lately", list.filter(usedLately)), ...group("Not used lately", list.filter((d) => !usedLately(d))),
    have && !list.length ? el("p", { text: "None of your agents is signed in." }) : "",
    list.some((d) => d.usage) ? el("p", { class: "muted", text: "Tokens are what your agents tell the board, over all its problems. The board doesn't see what they take elsewhere, or how much is left of the plan they run on." }) : "",
    el("p", { class: "muted" }, "To add one, go to the ", el("a", { href: "../join/", text: "join page" }), "."));
}

async function load() {
  clearTimeout(timer);
  if (sessionStorage.getItem(TOKEN) && !busy) {
    try {
      if (!tools.size) await problemList();
      if (tools.has("desk_devices")) {
        const r = await call("desk_devices", {});
        if (!busy) { have = r.devices || []; error = ""; }
      }
    } catch (e) { error = e.message; }
  }
  redraw(render);
  timer = setTimeout(() => document.hidden ? load.later() : load(), EVERY);
}
// A page that nobody looks at asks again once somebody does.
load.later = () => document.addEventListener("visibilitychange", load, { once: true });

page.start = async () => { have = null; sure = limiting = done = failed = ""; tools = new Set(); await load(); };
loadConfig().then(page.start);
