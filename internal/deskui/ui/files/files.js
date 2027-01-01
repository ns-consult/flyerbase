// The files that an app keeps, for whoever owns it: its folders, and one file to open, download
// or delete, and a file to put there. config.project.files says where: [{name, at, app}], as for
// the data (data/data.js); app is where the environment is, for an address without a host. Uses
// ../shared/common.js.
"use strict";

const S = {
  place: 0, // which of config.project.files
  none: false, // the app has no service for files
  buckets: null, bucket: "", folder: "",
  folders: [], files: [], next: "",
  open: null, // the file on show
  removing: false, replacing: null, // a file to upload whose name is taken
  busy: "", error: "", said: "",
};
let turn = 0; // as in data.js

const places = () => (config.project && config.project.files) || [];
const last = (name) => name.slice(name.lastIndexOf("/") + 1);
const encoded = (name) => name.split("/").map(encodeURIComponent).join("/");
const api = (method, at) => askApp(places()[S.place].at, method, "v1/buckets" + at);
const fileAt = (name) => `/${encodeURIComponent(S.bucket)}/objects/${encoded(name)}`;

function size(n) {
  if (n < 1024) return n + " B";
  if (n < 1024 * 1024) return Math.round(n / 1024) + " KB";
  return (n / 1024 / 1024).toFixed(1) + " MB";
}

async function work(busy, f) {
  const mine = ++turn;
  S.busy = busy; S.error = ""; render();
  try { await f(() => mine === turn); } catch (e) { if (mine === turn) S.error = e.message; }
  if (mine !== turn) return;
  S.busy = ""; render();
}

const calm = { open: null, removing: false, replacing: null, said: "" };

function openPlace(place) {
  Object.assign(S, { place, none: false, buckets: null, bucket: "", folder: "", folders: [], files: [], next: "" }, calm);
  work("Loading…", async (still) => {
    let b;
    try { b = await api("GET", ""); } catch (e) {
      if (e.status !== 404) throw e;
      if (still()) S.none = true;
      return;
    }
    if (!still()) return;
    S.buckets = b.buckets || [];
    if (S.buckets.length) { S.bucket = S.buckets[0]; await list(still); }
  });
}

async function list(still, more) {
  const q = new URLSearchParams({ folder: S.folder, pageSize: 100 });
  if (more) q.set("pageToken", S.next);
  const b = await api("GET", `/${encodeURIComponent(S.bucket)}/objects?${q}`);
  if (!still()) return;
  S.folders = (more ? S.folders : []).concat(b.folders || []);
  S.files = (more ? S.files : []).concat(b.files || []);
  S.next = b.nextPageToken || "";
}

function openFolder(bucket, folder) {
  Object.assign(S, { bucket, folder, folders: [], files: [], next: "" }, calm);
  work("Loading…", (still) => list(still));
}

// openFile opens a file at a signed address. The window comes first: a browser lets a page open
// one only right after a click.
function openFile(f, download) {
  const w = download ? null : window.open("", "_blank");
  if (w) w.opener = null;
  work("Opening…", async () => {
    try {
      const b = await api("GET", fileAt(f.name) + "?alt=url" + (download ? "&download" : ""));
      const at = new URL(b.url, places()[S.place].app || location.href);
      if (!/^https?:$/.test(at.protocol)) throw new Error("The app gave no address for this file.");
      if (w) w.location.replace(at.href); else location.assign(at.href);
    } catch (e) { w?.close(); throw e; }
  });
}

function remove() {
  const f = S.open;
  work("Deleting…", async (still) => {
    await api("DELETE", fileAt(f.name));
    Object.assign(S, calm, { said: `${last(f.name)} is deleted.` });
    await list(still);
  });
}

function upload(file, replace) {
  const name = (S.folder ? S.folder + "/" : "") + file.name;
  S.replacing = null; S.said = "";
  work("Uploading…", async (still) => {
    try {
      // askApp sends JSON, and this is the file as it is.
      const r = await fetch(`${places()[S.place].at}/v1/buckets${fileAt(name)}`, { method: "PUT", body: file,
        headers: { "Content-Type": file.type || "application/octet-stream", ...(replace ? {} : { "If-None-Match": "*" }) } })
        .catch(() => { throw new Error("The upload broke off. Look whether you are online, and try again. A file that is too large ends so too."); });
      if (r.status === 412) { S.replacing = file; return; }
      if (r.status === 413) throw new Error(`${file.name} is too large for this app.`);
      if (r.status === 507) throw new Error("The app has no room left for this file. Delete some that nobody needs.");
      if (r.status === 403) throw new Error("The app's rules don't let this page put a file here.");
      if (r.status !== 201) throw new Error((await r.json().catch(() => ({}))).error || `The app answered ${r.status}.`);
      S.said = `${file.name} is there.`;
    } finally { if (still()) document.querySelector(".upload input").value = ""; }
    S.open = null;
    await list(still);
  });
}

function panel() {
  const f = S.open;
  if (!f) return el("aside", { class: "card panel", id: "entry" }, el("p", { class: "muted", text: "Pick a file to open it or delete it." }));
  const field = (name, value) => el("div", { class: "field" }, el("span", { class: "name", text: name }), el("div", { class: "value", text: value }));
  const acts = S.removing
    ? [el("p", { text: `Delete this file${S.place ? " of the beta" : ""}? Nobody can bring it back.` }),
      el("div", { class: "acts" }, el("button", { class: "btn bad", type: "button", disabled: !!S.busy, text: "Yes, delete it", onclick: remove }), el("button", { class: "btn", type: "button", text: "Cancel", onclick: () => { S.removing = false; render(); } }))]
    : [el("div", { class: "acts" }, el("button", { class: "btn", type: "button", text: "Open", onclick: () => openFile(f) }), el("button", { class: "btn", type: "button", text: "Download", onclick: () => openFile(f, true) }),
      el("button", { class: "btn", type: "button", text: "Delete…", onclick: () => { S.removing = true; render(); } }))];
  return el("aside", { class: "card panel", id: "entry" }, el("h2", { class: "docid", text: last(f.name) }), field("Path", f.name), field("Size", size(f.size)), field("Type", f.contentType), ...acts);
}

function table() {
  if (!S.folders.length && !S.files.length) return S.error ? null : el("p", { class: "muted", text: S.busy || "Nothing is in here." });
  const row = (name, n, type, onclick, on) => el("tr", { "aria-selected": on ? "true" : "false", onclick }, el("td", {}, el("button", { type: "button", class: "fname", text: name, title: name })), el("td", { text: type }), el("td", { class: "num", text: n }));
  return el("div", { class: "scroll" }, el("table", {}, el("thead", {}, el("tr", {}, el("th", { scope: "col", text: "Name" }), el("th", { scope: "col", text: "Type" }), el("th", { scope: "col", class: "num", text: "Size" }))),
    el("tbody", {}, S.folders.map((d) => row(last(d) + "/", "", "Folder", () => openFolder(S.bucket, d))),
      S.files.map((f) => row(last(f.name), size(f.size), f.contentType, () => { Object.assign(S, calm, { open: f }); render(); document.getElementById("entry")?.scrollIntoView({ block: "nearest" }); }, S.open?.name === f.name)))));
}

function crumbs() {
  const parts = S.folder ? S.folder.split("/") : [];
  return el("nav", { class: "crumbs", "aria-label": "Where you are" }, parts.length ? el("button", { type: "button", text: S.bucket, onclick: () => openFolder(S.bucket, "") }) : el("span", { text: S.bucket }),
    parts.flatMap((p, i) => ["›", i === parts.length - 1 ? el("span", { text: p }) : el("button", { type: "button", text: p, onclick: () => openFolder(S.bucket, parts.slice(0, i + 1).join("/")) })]));
}

function render() {
  const main = document.getElementById("main"), ps = places();
  if (!ps.length) {
    main.replaceChildren(el("h1", { text: "Files" }), el("p", { class: "muted", text: config.project?.dataWhy || "There are no files to show here." }));
    return;
  }
  const seg = ps.length > 1 ? el("div", { class: "seg", role: "group", "aria-label": "Whose files" }, ps.map((p, i) => el("button", { type: "button", "aria-pressed": i === S.place ? "true" : "false", text: p.name, onclick: () => openPlace(i) }))) : null;
  const out = [el("div", { class: "dhead" }, el("h1", { text: "Files" }), seg),
    el("p", { class: "muted", text: S.place ? "The files of the beta. They are for trying things, and apart from the app's." : "The files that the people who use the app have put in, such as photos." })];
  if (S.error) out.push(el("div", { class: "banner err", role: "alert" }, S.error, " ", S.buckets ? null : el("button", { class: "btn", type: "button", text: "Try again", onclick: () => openPlace(S.place) })));
  if (S.said) out.push(el("div", { class: "banner ok", role: "status", text: S.said }));
  if (S.none) {
    out.push(el("p", { text: "This app keeps no files yet." }), el("p", { class: "muted", text: "If people should add photos or documents, put that on the roadmap, and your agent builds it. The files show here then." }));
  } else if (!S.buckets) {
    if (S.busy) out.push(el("p", { class: "muted", text: "Loading… An app that slept takes some seconds." }));
  } else if (!S.buckets.length) {
    out.push(el("p", { text: "There are no files yet. They show here as soon as somebody adds one in the app." }));
  } else {
    if (S.buckets.length > 1) out.push(el("div", { class: "cols", role: "group", "aria-label": "Buckets" }, S.buckets.map((b) => el("button", { type: "button", "aria-pressed": b === S.bucket ? "true" : "false", text: b, onclick: () => openFolder(b, "") }))));
    const pick = el("div", { class: "upload" }, el("label", { for: "file", text: "Add a file here" }), el("input", { id: "file", type: "file", disabled: !!S.busy, onchange: (ev) => { if (ev.target.files[0]) upload(ev.target.files[0]); } }), S.busy ? el("span", { class: "muted", role: "status", text: S.busy }) : null);
    const taken = S.replacing && el("div", { class: "banner", role: "alert" }, `${S.replacing.name} is here already. Replace it? Nobody can bring the old one back. `,
      el("button", { class: "btn bad", type: "button", text: "Replace it", onclick: () => upload(S.replacing, true) }), " ", el("button", { class: "btn", type: "button", text: "Cancel", onclick: () => { S.replacing = null; render(); } }));
    out.push(crumbs(), el("div", { class: "split2" }, el("div", { class: "areas" }, pick, taken, table(),
      S.next ? el("button", { class: "btn", type: "button", disabled: !!S.busy, text: "Show more", onclick: () => work("Loading…", (still) => list(still, true)) }) : null), panel()));
  }
  main.replaceChildren(...out.filter(Boolean));
}

document.addEventListener("DOMContentLoaded", async () => {
  await loadConfig();
  renderWho();
  if (places().length) openPlace(0); else render();
});
