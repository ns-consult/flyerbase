// Your devices: where a person's own agents are signed in, what each does now, and a
// button that takes one out (docs/problems.md, "Your devices"). It is flyerbase desk
// devices, without a terminal. Uses ../shared/common.js and ../shared/live.js.
"use strict";

const EVERY = 15000;
const LATELY = 24 * 3600000;

// have is what the desk last said, or null. sure is the device whose removal is asked about.
let have = null, sure = "", busy = false, done = "", failed = "", timer = 0;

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

function deviceCard(d) {
  const key = keyOf(d), name = agentName(d.agent);
  const facts = [d.lastUsedAt ? "Last used " + ago(d.lastUsedAt) : "", d.signedInAt ? "signed in " + day(d.signedInAt) : ""].filter(Boolean).join(" · ");
  return el("section", { class: "card device" },
    el("div", { class: "cardhead" },
      el("div", {}, el("h3", { text: begin(name) + (d.machine ? " on " + machine(d) : "") }), el("span", { class: "muted", text: [d.client, d.model].filter(Boolean).join(" · ") })),
      sure === key ? null : el("button", { class: "btn", type: "button", "data-keep": "remove:" + key, "aria-label": `Remove ${name}${d.machine ? " on " + machine(d) : ""}`, disabled: busy, text: "Remove",
        onclick: () => { sure = key; done = failed = ""; redraw(render);
          const leave = [...document.querySelectorAll("[data-keep]")].find((b) => b.dataset.keep === "leave:" + key);
          if (leave) leave.focus();
        } })),
    (d.doing || []).map((a) => doingLine(d, a)),
    el("div", { class: "muted", text: facts }),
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

page.start = async () => { have = null; sure = done = failed = ""; tools = new Set(); await load(); };
loadConfig().then(page.start);
