// The console's menu: pages, and groups that open and close. A group opens
// when you go to a page in it, and otherwise stays as you left it. On a wide
// screen the menu shrinks to its icons, on a phone it opens from the bar at
// the top. Plain DOM like app.js; values set with textContent.
"use strict";

const navBox = document.getElementById("nav");
const navToggle = document.getElementById("nav-toggle");
const phone = matchMedia("(max-width: 900px)");

// What this browser keeps of the menu: small, and which groups are open.
const navKept = (() => {
  try { return { open: {}, ...JSON.parse(localStorage.getItem("fb-console-menu")) }; } catch { return { open: {} }; }
})();
function keepNav() {
  try { localStorage.setItem("fb-console-menu", JSON.stringify(navKept)); } catch { /* private window: this page only */ }
}

let navAt = ""; // the page shown, by its entry's id
let navProblems = null; // the desk's problems, once read
let drawer = false; // open on a phone

const navIcons = {
  overview: "M3 3h6v6H3zM11 3h6v4h-6zM11 9h6v8h-6zM3 11h6v6H3z",
  problem: "M4 5h4v4H4zM12 11h4v4h-4zM8 7h3a3 3 0 0 1 3 3v1",
  swarms: "M10 3v4M10 7l-5 6M10 7l5 6M3.5 13h3v3h-3zM13.5 13h3v3h-3zM8.5 3h3v3h-3z",
  devices: "M3 4h14v9H3zM7 16h6M10 13v3",
  services: "M3 4h14v5H3zM3 11h14v5H3zM6 6.5h.01M6 13.5h.01",
  analytics: "M3 17h14M5.5 14V9M10 14V4M14.5 14V7",
};
function navIcon(name) {
  return svg("svg", { viewBox: "0 0 20 20", class: "nav-icon", "aria-hidden": "true" }, svg("path", { d: navIcons[name] }));
}

// navEntries is the whole menu for this viewer. An entry with items is a group.
function navEntries(o) {
  const down = o.services.filter((s) => s.state === "down").length;
  const problems = !o.desk ? [] : navProblems && navProblems.length ? navProblems : [{ title: "Shared problems" }];
  return [
    { id: "overview", icon: "overview", text: "Overview", href: "#/" },
    ...problems.map((p) => {
      const to = (page, more) => `desk/${page}/` + (p.id ? "?problem=" + encodeURIComponent(p.id) + (more || "") : "");
      const locks = p.status && (p.status.counts || {})["waiting-for-lock"];
      return { id: "problem:" + (p.id || ""), icon: "problem", text: p.title || p.id, open: true,
        note: p.status ? `${doneOf(p.status)}/${realItems(p.status).length}` : "", noteSays: "items done",
        items: [
          { text: "Agents", href: to("mine") },
          { text: "Live map", href: to("problems") },
          { text: "Ideas", href: to("ideas") },
          { text: "Progress", href: to("progress") },
          p.owns && { text: "People", href: to("progress", "&view=people") },
          { text: "Tests to lock", href: to("locks"), note: locks || "", noteSays: "waiting" },
          { text: "Release", href: to("release") },
          { text: "Join", href: to("join") },
        ].filter(Boolean).map((i) => ({ ...i, id: `problem:${p.id || ""}:${i.text}` })) };
    }),
    o.desk && o.viewer && o.viewer.email && { id: "devices", icon: "devices", text: "Your devices", href: "desk/devices/" },
    { id: "swarms", icon: "swarms", text: "Swarms", note: o.swarms.length || "", noteSays: "swarms", empty: "None configured",
      items: o.swarms.map((s) => ({ id: "swarm:" + s.name, text: s.name, href: "#/swarms/" + encodeURIComponent(s.name),
        note: `${s.ready}/${s.members.length}`, noteSays: "agents ready" })) },
    { id: "services", icon: "services", text: "Services", href: "#/services", note: down ? down + " down" : "", bad: down > 0 },
    o.visits && { id: "analytics", icon: "analytics", text: "Analytics",
      items: analyticsParts.map((p) => ({ id: "analytics:" + p.id, text: p.text, href: "#/analytics/" + p.id })) },
  ].filter(Boolean);
}

function navNote(e) {
  return e.note ? el("span", { class: "nav-note" + (e.bad ? " bad" : "") }, String(e.note), e.noteSays && el("span", { class: "unseen", text: " " + e.noteSays })) : null;
}

function navLink(e) {
  return el("a", { href: e.href, "data-nav": e.id, "data-keep": "nav:" + e.id, title: e.icon ? e.text : null },
    e.icon && navIcon(e.icon), el("span", { class: "nav-text", text: e.text }), navNote(e));
}

function navGroup(e, k) {
  const list = "nav-group-" + k;
  const head = el("button", { type: "button", "data-group": e.id, "data-keep": "nav:" + e.id, "aria-controls": list, title: e.text },
    navIcon(e.icon), el("span", { class: "nav-text", text: e.text }), navNote(e),
    svg("svg", { viewBox: "0 0 20 20", class: "nav-chevron", "aria-hidden": "true" }, svg("path", { d: "M7 5l5 5-5 5" })));
  const group = el("li", { class: "nav-group" }, head, el("div", { class: "nav-fold", id: list },
    el("ul", {}, e.items.length ? e.items.map((i) => el("li", {}, navLink(i))) : el("li", { class: "nav-none", text: e.empty || "Nothing here" }))));
  openGroup(group, navKept.open[e.id] ?? !!e.open);
  head.addEventListener("click", () => {
    // Among icons only there is no room for the group's pages.
    const small = navSmall();
    if (small) { navKept.small = false; layNav(); }
    navKept.open[e.id] = small || !group.classList.contains("open");
    openGroup(group, navKept.open[e.id]);
    keepNav();
    // Once unfolded, bring what is below the menu's edge into view.
    if (navKept.open[e.id]) setTimeout(() => group.scrollIntoView({ block: "nearest" }), 220);
  });
  return group;
}

function openGroup(group, open) {
  group.classList.toggle("open", open);
  group.firstChild.setAttribute("aria-expanded", String(open));
}

function drawMenu() {
  if (!overview) return;
  document.getElementById("menu").replaceChildren(...navEntries(overview).map((e, k) => e.items ? navGroup(e, k) : el("li", {}, navLink(e))));
  markNav();
}

// markNav shows which page this is. Its group carries the mark while closed.
function markNav() {
  for (const a of document.querySelectorAll("#menu a")) {
    if (a.dataset.nav === navAt) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current");
  }
  for (const g of document.querySelectorAll("#menu .nav-group")) g.classList.toggle("here", !!g.querySelector("[aria-current]"));
}

// setNav says which page is open, and opens its group.
function setNav(id) {
  navAt = id;
  const group = id.startsWith("swarm:") ? "swarms" : id.startsWith("analytics:") ? "analytics" : "";
  if (group) {
    navKept.open[group] = true;
    keepNav();
    const head = document.querySelector(`#menu [data-group="${group}"]`);
    if (head) openGroup(head.parentElement, true);
  }
  markNav();
}

// renderNav draws the menu again from the overview, and once more when the
// desk has told where its problems stand.
function renderNav() {
  const o = overview;
  document.getElementById("env").textContent = `${o.project} / ${o.env}`;
  const draw = () => letGo().then(() => keepFocus(drawMenu));
  draw();
  loadProblems(o).then((ps) => { navProblems = ps; draw(); }).catch(() => {});
}

const navSmall = () => !!navKept.small && !phone.matches;

// layNav puts the menu's size on the page: icons only, or the phone's drawer.
function layNav() {
  document.body.classList.toggle("nav-small", navSmall());
  navBox.classList.toggle("drawn", phone.matches && drawer);
  navToggle.setAttribute("aria-expanded", String(phone.matches ? drawer : !navKept.small));
}

function closeDrawer(focus) {
  if (!drawer) return;
  drawer = false;
  layNav();
  if (focus) navToggle.focus();
}

navToggle.addEventListener("click", () => {
  if (phone.matches) drawer = !drawer;
  else { navKept.small = !navKept.small; keepNav(); }
  layNav();
});
phone.addEventListener("change", () => { drawer = false; layNav(); });
navBox.addEventListener("click", (e) => {
  const a = e.target.closest("a");
  if (!a) return;
  closeDrawer();
  // The page that is open already: no change of address, so show it again.
  if (a.getAttribute("href").startsWith("#") && a.hash === location.hash && !(e.metaKey || e.ctrlKey || e.shiftKey)) route();
});
addEventListener("keydown", (e) => { if (e.key === "Escape") closeDrawer(true); });
addEventListener("pointerdown", (e) => { if (!navBox.contains(e.target)) closeDrawer(); });
navBox.addEventListener("focusout", (e) => { if (e.relatedTarget && !navBox.contains(e.relatedTarget)) closeDrawer(); });
layNav();
