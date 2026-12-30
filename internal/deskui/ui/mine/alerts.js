// Alerts on the reader's own phone or computer (docs/problems.md, "Alerts"): turn them on
// for this browser, say when to be left alone, and take a browser out. The desk sends them,
// sw.js shows them. Uses ../shared/common.js, and problem and render from mine.js.
"use strict";

const ALERT_ID = "flyerbase.desk.alerts."; // which of the desk's browsers this one is, by problem
let alerts = null, alertsOf = ""; // desk_alerts' answer, and the problem that it is about
let alerting = { busy: "", error: "", done: "" };

const myZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
const canPush = () => "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
const isApple = () => /iPhone|iPad/.test(navigator.userAgent) || (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);
const hasAlerts = () => !!config.pushKey && !!viewer() && tools.has("desk_alerts");
const deviceName = () => (/iPhone/.test(navigator.userAgent) ? "iPhone" : /iPad/.test(navigator.userAgent) || isApple() ? "iPad" : /Android/.test(navigator.userAgent) ? "Android phone" : /Mac/.test(navigator.userAgent) ? "Mac" : /Windows/.test(navigator.userAgent) ? "Windows computer" : "Computer");

function thisDevice(id) {
  try {
    if (id === undefined) return localStorage.getItem(ALERT_ID + problem) || "";
    if (id) localStorage.setItem(ALERT_ID + problem, id); else localStorage.removeItem(ALERT_ID + problem);
  } catch { /* a browser that keeps nothing */ }
  return id || "";
}

async function readAlerts() {
  if (!hasAlerts() || !problem) return;
  const asked = problem;
  try { const r = await call("desk_alerts", { problem: asked }); if (asked === problem) { alerts = r; alertsOf = asked; } } catch (e) { alerting.error = e.message; }
}

const keyBytes = (key) => Uint8Array.from(atob(key.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));

// subscribed is this browser's address for alerts. One made for another key of the desk's
// is of no use any more.
async function subscribed() {
  await navigator.serviceWorker.register("sw.js");
  const push = (await navigator.serviceWorker.ready).pushManager, key = keyBytes(config.pushKey), old = await push.getSubscription();
  if (old) {
    const was = old.options && old.options.applicationServerKey;
    if (was && String(new Uint8Array(was)) === String(key)) return old;
    await old.unsubscribe();
  }
  return push.subscribe({ userVisibleOnly: true, applicationServerKey: key });
}

// change runs one thing at a time, and says what came of it.
async function change(what, done, does) {
  alerting = { busy: what, error: "", done: "" }; render();
  try { await does(); alerting.done = done; } catch (e) { alerting.error = e.message; }
  alerting.busy = ""; render();
}

const turnOn = () => change("on", "Alerts are on here. Send a test to see one.", async () => {
  // Asked first: some browsers only let a tap ask, and forget it after a wait.
  if ((await Notification.requestPermission()) !== "granted") throw new Error("This browser doesn't let the page show alerts. Allow notifications for it in the browser's settings, and try again.");
  const r = await call("desk_alerts", { problem, on: { subscription: JSON.stringify(await subscribed()), name: deviceName() }, quiet: quietNow() });
  alerts = r; alertsOf = problem;
  thisDevice(r.id || "");
});

const turnOff = (id) => change("off-" + id, "That one gets no alerts any more.", async () => {
  alerts = await call("desk_alerts", { problem, off: id }); alertsOf = problem;
  if (id === thisDevice()) thisDevice("");
});

const quietNow = () => (alerts && alerts.quiet) || { from: "22:00", to: "07:00", zone: myZone() };

const hourText = (h) => new Date(2000, 0, 1, h).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
function hourPick(which, label) {
  const q = quietNow();
  return el("label", {}, label + " ", el("select", { "data-keep": "quiet-" + which, disabled: !!alerting.busy, onchange: (e) => {
    const quiet = { ...q, zone: myZone(), [which]: e.target.value };
    change("quiet", "Saved.", async () => { alerts = await call("desk_alerts", { problem, quiet }); });
  } }, Array.from({ length: 24 }, (_, h) => { const v = String(h).padStart(2, "0") + ":00"; return el("option", { value: v, selected: v === q[which], text: hourText(h) }); })));
}

// alertsCard is the whole of it. A desk that sends no alerts has none.
function alertsCard() {
  if (!hasAlerts() || !alerts || alertsOf !== problem) return null;
  const list = alerts.devices || [], here = list.find((d) => d.id === thisDevice()), busy = !!alerting.busy;
  const on = here ? null : canPush() ? el("div", {}, el("button", { class: "btn pri", type: "button", disabled: busy, "data-keep": "alerts-on", text: alerting.busy === "on" ? "Turning on…" : `Turn on alerts on this ${/phone/i.test(deviceName()) ? "phone" : "device"}`, onclick: turnOn }))
    : isApple() ? el("div", {}, el("p", { text: `An ${deviceName()} only shows alerts of pages on its Home Screen:` }),
      el("ol", {}, el("li", { text: "Tap Share in Safari, then Add to Home Screen." }), el("li", { text: "Open Flyerbase from the Home Screen and sign in there." }), el("li", { text: "Come back to this box and turn alerts on." })))
      : el("p", { text: "This browser can't show alerts. Try it in Chrome, Edge, Firefox or Safari." });
  return el("section", { class: "card mcard", id: "alerts" }, el("h2", { text: "Alerts" }),
    el("p", { text: "You get one when:" }),
    el("ul", {}, el("li", { text: "an agent proves a fault that nobody has judged" }), el("li", { text: "tests have waited an hour and no agent that may attack them is awake" }), el("li", { text: "a release is ready for you" })),
    on,
    list.length ? el("div", {}, list.map((d) => el("div", { class: "alertrow" }, el("span", {}, el("b", { text: d.name || "A browser" }), d.id === thisDevice() ? " (this one)" : "", el("small", { text: `on since ${ago(d.at)}` })),
      el("button", { class: "btn", type: "button", disabled: busy, "data-keep": "off-" + d.id, "aria-label": `Turn off alerts on ${d.name || "that browser"}`, text: alerting.busy === "off-" + d.id ? "Turning off…" : "Turn off", onclick: () => turnOff(d.id) })))) : null,
    list.length ? el("div", { class: "quiet" }, hourPick("from", "Quiet from"), hourPick("to", "until")) : null,
    list.length ? el("p", { class: "muted", text: "What comes up in that time reaches you in one alert afterwards." }) : null,
    list.length ? el("div", {}, el("button", { class: "btn", type: "button", disabled: busy, "data-keep": "alerts-test", text: alerting.busy === "test" ? "Sending…" : "Send a test", onclick: () => change("test", "Sent. It should show within a few seconds.", () => call("desk_alerts", { problem, test: true })) })) : null,
    alerting.error ? el("div", { class: "banner err", role: "alert", text: alerting.error }) : alerting.done ? el("div", { class: "banner ok", role: "status", text: alerting.done }) : null);
}
