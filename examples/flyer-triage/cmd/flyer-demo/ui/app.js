// The flyer triage demo in a browser: the same story as hack/demo.sh.
// Every call goes through this page's host to the platform APIs, as Alice
// or Carol. The platform's rules decide what each of them may do.
"use strict";

const $ = (s) => document.querySelector(s);
let alice = null, carol = null;
let flyers = [];
const uploads = new Map(); // flyer id -> {at, logged: Set}
let polling = null;

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === "class") e.className = v;
    else if (k.startsWith("data-")) e.setAttribute(k, v);
    else e[k] = v;
  }
  for (const k of kids) if (k != null) e.append(k);
  return e;
}

function log(who, what, kind) {
  $("#log-wrap").hidden = false;
  const t = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  $("#log").prepend(el("li", { class: kind || "" }, el("time", {}, t), el("b", {}, who), " ", what));
}

async function api(method, path, token, body, type) {
  const headers = {};
  if (token) headers.Authorization = "Bearer " + token;
  if (type) headers["Content-Type"] = type;
  const res = await fetch(path, { method, headers, body });
  const text = await res.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { /* not JSON */ }
  return { status: res.status, ok: res.ok, json, text };
}

async function start() {
  const btn = $("#start");
  btn.disabled = true;
  btn.textContent = "Signing in…";
  $("#start-error").hidden = true;
  try {
    const [s, f] = await Promise.all([api("POST", "/api/session"), api("GET", "/api/flyers")]);
    if (!s.ok) throw new Error(s.text || "HTTP " + s.status);
    alice = s.json.alice; carol = s.json.carol; flyers = f.json || [];
  } catch (e) {
    $("#start-error").textContent = "Could not start: " + e.message;
    $("#start-error").hidden = false;
    btn.disabled = false;
    btn.textContent = "Start the demo";
    return;
  }
  btn.textContent = "Restart with new users";
  btn.disabled = false;
  uploads.clear();
  $("#events").replaceChildren(el("p", { class: "empty" }, "No events yet. Upload a flyer."));
  $("#log").replaceChildren();
  $("#alice-uid").textContent = alice.uid;
  $("#carol-uid").textContent = carol.uid;
  $("#people").hidden = false;
  $("#story").hidden = false;
  document.querySelectorAll(".steps button").forEach((b, i) => { b.disabled = i > 0; });
  log("Auth API", "signed in Alice and Carol anonymously; an admin workload gave Carol the approver role.");
  renderGallery();
  if (!polling) polling = setInterval(poll, 1500);
}

function renderGallery() {
  const g = $("#gallery");
  g.replaceChildren();
  for (const f of flyers) {
    const b = el("button", { class: "flyer", title: "Upload " + (f.title || f.id) },
      el("img", { src: "/flyers/" + f.id + ".png", alt: f.title || f.id, loading: "lazy" }),
      el("span", {}, f.title || "Untitled"));
    b.addEventListener("click", () => upload(f.id));
    g.append(b);
  }
}

function title(id) {
  const f = flyers.find((x) => x.id === id);
  return (f && f.title) || id;
}

async function upload(id) {
  const img = await fetch("/flyers/" + id + ".png");
  const blob = await img.blob();
  const path = "/api/storage/v1/buckets/uploads/objects/flyers/" + alice.uid + "/" + id + ".png";
  const r = await api("PUT", path, alice.token, blob, "image/png");
  if (!r.ok) {
    log("Storage API", "refused the " + title(id) + " upload: " + r.status + " " + r.text, "bad");
    return;
  }
  uploads.set(id, { at: Date.now(), logged: new Set() });
  log("Alice", "uploaded the " + title(id) + " flyer. Storage wrote it and put object.finalized on JetStream.");
  const next = document.querySelector('.steps button[data-flyer="08-overlap-same-venue"]');
  if (id === "01-jazz-night" && next) next.disabled = false;
  poll();
}

async function poll() {
  if (!alice || uploads.size === 0) return;
  const q = JSON.stringify({ collection: "events", where: [{ field: "owner", op: "==", value: alice.uid }], limit: 50 });
  const r = await api("POST", "/api/data/v1/query", alice.token, q, "application/json");
  if (!r.ok) return;
  const byFlyer = new Map();
  for (const d of r.json.documents || []) {
    const m = /flyers\/[^/]+\/([^/]+)\.png$/.exec(d.data.source || "");
    if (m) byFlyer.set(m[1], d);
  }
  renderEvents(byFlyer);
}

function note(id, key, who, text, kind) {
  const u = uploads.get(id);
  if (!u || u.logged.has(key)) return;
  u.logged.add(key);
  log(who, text, kind);
}

function renderEvents(byFlyer) {
  const box = $("#events");
  box.replaceChildren();
  const ids = [...uploads.keys()].reverse();
  if (ids.length === 0) box.append(el("p", { class: "empty" }, "No events yet. Upload a flyer."));
  for (const id of ids) {
    const doc = byFlyer.get(id);
    const d = doc ? doc.data : null;
    const status = !d ? "reading" : d.published ? "published" : d.status === "flagged" ? "flagged" : d.status === "ok" ? "checked" : "extracted";
    if (d) note(id, "x", "Extractor agent", "read the " + title(id) + " flyer and wrote " + doc.path + ".");
    if (d && (d.status === "ok" || d.status === "flagged"))
      note(id, "c", "Checker agent", "compared " + doc.path + " with the calendar: " + d.status + ".", d.status === "flagged" ? "warn" : "");
    if (d && d.published) note(id, "p", "Publisher function", "published " + doc.path + ".", "good");

    const stages = ["uploaded", "extracted", "checked", "published"];
    const reached = { reading: 1, extracted: 2, checked: 3, flagged: 3, published: 4 }[status];
    const bar = el("ol", { class: "stages" });
    stages.forEach((s, i) => bar.append(el("li", { class: i < reached ? (status === "flagged" && i === 2 ? "on warn" : "on") : "" }, s === "checked" && status === "flagged" ? "flagged" : s)));

    const facts = el("dl", {});
    if (d) {
      const add = (k, v) => { facts.append(el("dt", {}, k), el("dd", {}, v == null || v === "" ? "?" : String(v))); };
      add("Title", d.title); add("Venue", d.venue); add("Starts", d.start); if (d.end) add("Ends", d.end);
      if (d.lowConfidence && d.lowConfidence.length) add("Unsure about", d.lowConfidence.join(", "));
    } else {
      facts.append(el("p", { class: "muted" }, "The extractor agent is reading the flyer…"));
    }
    const card = el("article", { class: "event " + status },
      el("img", { src: "/flyers/" + id + ".png", alt: "" }),
      el("div", { class: "body" }, el("h3", {}, (d && d.title) || title(id)), bar, facts));
    if (d && d.flags && d.flags.length) {
      const fl = el("ul", { class: "flags" });
      for (const f of d.flags) fl.append(el("li", {}, el("b", {}, f.kind), " " + f.reason));
      card.querySelector(".body").append(fl);
    }
    if (d && d.status === "flagged" && !d.published) {
      const eid = doc.path.replace(/^events\//, "");
      const row = el("div", { class: "approve" });
      const asAlice = el("button", {}, "Approve as Alice");
      const asCarol = el("button", { class: "primary" }, "Approve as Carol");
      asAlice.addEventListener("click", () => approve(eid, alice, "Alice"));
      asCarol.addEventListener("click", () => approve(eid, carol, "Carol"));
      row.append(asAlice, asCarol, el("small", {}, "Held by the rule publish-flagged-needs-approval."));
      card.querySelector(".body").append(row);
    }
    box.append(card);
  }
}

async function approve(eventId, who, name) {
  const id = "demo-" + Date.now() + "-" + name.toLowerCase();
  const body = JSON.stringify({ event: eventId, decision: "granted", approver: who.uid });
  const r = await api("POST", "/api/data/v1/documents/approvals/" + id, who.token, body, "application/json");
  if (r.status === 403) log("Rules", name + " may not approve this event (403): you can't approve your own flyer.", "bad");
  else if (r.ok) log(name, "granted approvals/" + id + ". The publisher function wakes on the approval.", "good");
  else log("Data API", name + "'s approval got " + r.status + ": " + r.text, "bad");
}

document.addEventListener("DOMContentLoaded", () => {
  $("#start").addEventListener("click", start);
  document.querySelectorAll(".steps button").forEach((b) => b.addEventListener("click", () => upload(b.dataset.flyer)));
});
