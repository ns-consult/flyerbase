// The Analytics page, which only the console's owners see. Each section reads
// its own /api/admin/ path, which the server refuses to anyone else. Add a
// section to adminSections and it joins the page. Plain DOM like app.js;
// values set with textContent.
"use strict";

// {when: may this viewer see it, view: its element, which loads itself}
const adminSections = [{ when: (o) => o.visits, view: visitsSection }];

// The page's parts, as the menu lists them. A part's element has the id
// "part-" and its own.
const analyticsParts = [{ id: "visitors", text: "Visitors" }, { id: "pages", text: "Pages" }, { id: "sources", text: "Came from" },
  { id: "places", text: "Places" }, { id: "devices", text: "Devices" }];
let partAsked = ""; // to go to once the numbers are there

async function pageAnalytics(part) {
  setNav("analytics:" + part);
  const o = await loadOverview();
  const mine = adminSections.filter((s) => s.when(o));
  const v = o.viewer || {};
  partAsked = part === analyticsParts[0].id ? "" : part;
  show(el("h1", { text: "Analytics" }),
    el("p", { class: "sub", text: mine.length ? "Only you see this page. Visitors to the console don't." : "Nothing to show here." }),
    !mine.length && v.signInUrl ? el("p", {}, "This page is for the console's owner. ", el("a", { href: v.signInUrl, text: "Sign in" })) : null,
    ...mine.map((s) => s.view()));
}

// showPart goes to one part of the page, now or once its numbers are read.
function showPart(part) {
  setNav("analytics:" + part);
  if (part === analyticsParts[0].id) { partAsked = ""; scrollTo({ top: 0 }); main.focus({ preventScroll: true }); return; }
  const at = document.getElementById("part-" + part);
  partAsked = at ? "" : part;
  if (!at) return;
  at.tabIndex = -1;
  at.focus({ preventScroll: true });
  at.scrollIntoView({ block: "start" });
  at.classList.remove("found");
  void at.offsetWidth; // so the flash starts again
  at.classList.add("found");
}

const visitRanges = [7, 30, 90];

function visitsSection() {
  const body = el("div", {}, el("p", { class: "muted", text: "Loading…" }));
  const box = el("section", { class: "visits", "aria-label": "Website visitors" });
  let asked = 0;
  const load = async (days) => {
    const mine = ++asked;
    for (const b of seg.children) b.setAttribute("aria-pressed", String(Number(b.dataset.days) === days));
    body.classList.add("stale");
    try {
      const v = await get("api/admin/visits?days=" + days);
      if (mine === asked) {
        body.replaceChildren(...visitsBody(v));
        if (partAsked && body.isConnected) showPart(partAsked);
      }
    } catch (e) {
      if (mine === asked) body.replaceChildren(el("p", { class: "errors", role: "alert", text: "The visitor numbers could not be read: " + (e.message || e) }));
    }
    if (mine === asked) body.classList.remove("stale");
  };
  const seg = el("div", { class: "seg", role: "group", "aria-label": "Days shown" }, visitRanges.map((d) => {
    const b = el("button", { type: "button", "data-days": d, "aria-pressed": "false", text: d + " days" });
    b.addEventListener("click", () => load(d));
    return b;
  }));
  box.append(el("h2", { text: "Website visitors" }), seg, body);
  load(30);
  return box;
}

const visitDay = (d) => new Date(d + "T00:00:00Z").toLocaleDateString([], { month: "short", day: "numeric", timeZone: "UTC" });

function visitsBody(v) {
  if (!v.visitors && !v.before) {
    return [el("p", { class: "empty", text: `No visitors to ${v.site} counted in these ${v.days} days yet.` })];
  }
  const diff = v.visitors - v.before;
  const change = !v.before ? "Nothing counted in the period before" :
    diff === 0 ? `Same as the ${v.days} days before` : `${n(Math.abs(diff))} ${diff > 0 ? "more" : "fewer"} than the ${v.days} days before`;
  return [
    el("div", { class: "grid tiles2" },
      el("div", { class: "card" }, el("div", { class: "muted", text: "Visitors" }), el("div", { class: "figure", text: n(v.visitors) }), el("div", { class: "muted", text: change })),
      el("div", { class: "card" }, el("div", { class: "muted", text: "Pages read" }), el("div", { class: "figure", text: n(v.pages) }),
        el("div", { class: "muted", text: v.visitors ? `${(v.pages / v.visitors).toFixed(1)} for each visitor` : "" }))),
    visitsChart(v),
    el("div", { class: "grid lists" },
      visitList("Pages", "Visitors", v.top.map((p) => ({ ...p, href: `https://${v.site}${p.name}` })), "pages"),
      visitList("Came from", "Visitors", v.referrers, "sources"), visitList("Countries", "Visitors", v.countries, "places"),
      v.cities ? visitList("Cities (rough)", "Visitors", v.cities) : null,
      visitList("Browsers", "Visitors", v.browsers, "devices"), visitList("Screens", "Visitors", v.screens)),
    el("p", { class: "muted note", text: `Counted on ${v.site} without cookies. The same browser counts again as a new visitor after 8 hours, and visitors with an ad blocker may be missed. Days are in UTC.` }),
    v.cities ? el("p", { class: "muted note" }, "Cities come from shortened addresses and are often a town or two off, most of all for phones and VPNs. ",
      el("a", { href: "https://db-ip.com", rel: "noopener", text: "IP Geolocation by DB-IP" })) : null,
  ].filter(Boolean);
}

// visitList is one top list, with a bar behind each count. part is its id
// for the menu, if it starts one.
function visitList(title, what, rows, part) {
  const most = Math.max(1, ...rows.map((r) => r.count));
  return el("div", { class: "card", id: part && "part-" + part }, rows.length ? el("table", { class: "plain" },
    el("thead", {}, el("tr", {}, el("th", { text: title }), el("th", { class: "num", text: what }))),
    el("tbody", {}, rows.map((r) => {
      const bar = el("span", { class: "vbar", "aria-hidden": "true" });
      bar.style.width = (100 * r.count) / most + "%";
      return el("tr", {}, el("td", { title: r.title }, r.href ? el("a", { href: r.href, rel: "noopener", text: r.name }) : r.name, bar),
        el("td", { class: "num", text: n(r.count) }));
    }))) : [el("h3", { text: title }), el("p", { class: "empty", text: "Nothing yet" })]);
}

const svg = (tag, attrs, ...kids) => {
  const e = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, x] of Object.entries(attrs || {})) e.setAttribute(k, x);
  e.append(...kids);
  return e;
};

// niceTop rounds the axis up to a clean number with a whole half.
function niceTop(m) {
  if (m <= 2) return 2;
  const p = 10 ** Math.floor(Math.log10(m));
  return [1, 2, 4, 6, 8, 10].map((k) => k * p).find((k) => k >= m && k % 2 === 0) || 10 * p;
}

// visitsChart draws visitors per day as columns, with a tooltip on hover
// and keyboard focus, and the same numbers as a table under it.
function visitsChart(v) {
  // Drawn to the screen's size, so its text stays readable on a phone.
  const small = window.innerWidth < 700;
  const W = small ? 360 : 900, H = 220, L = 44, B = 24, T = 10;
  const top = niceTop(Math.max(...v.daily.map((d) => d.visitors)));
  const slot = (W - L) / v.daily.length;
  const w = Math.min(24, Math.max(1.5, slot > 6 ? slot - 2 : slot - 1));
  const y = (x) => T + (H - T - B) * (1 - x / top);
  const tip = el("div", { class: "vtip", hidden: "hidden" });
  const pic = svg("svg", { viewBox: `0 0 ${W} ${H}`, role: "group", "aria-label": `Visitors per day, last ${v.days} days` });
  for (const t of [0, top / 2, top]) {
    const label = svg("text", { x: L - 8, y: y(t) + 4, "text-anchor": "end", class: "vaxis" });
    label.textContent = n(t);
    pic.append(svg("line", { x1: L, x2: W, y1: y(t), y2: y(t), class: "vgrid" }), label);
  }
  const every = Math.ceil(v.daily.length / (small ? 4 : 7));
  v.daily.forEach((d, i) => {
    const mid = L + slot * (i + 0.5), h = y(0) - y(d.visitors), r = Math.min(4, w / 2, h);
    const g = svg("g", { class: "vday", tabindex: "0", role: "img", "aria-label": `${visitDay(d.day)}: ${d.visitors} visitors, ${d.pages} pages read` });
    g.append(svg("rect", { x: L + slot * i, y: T, width: slot, height: H - T - B, class: "vhit" }));
    if (h > 0) g.append(svg("path", { class: "vcol", d: `M${mid - w / 2},${y(0)}v${-(h - r)}q0,${-r} ${r},${-r}h${w - 2 * r}q${r},0 ${r},${r}v${h - r}z` }));
    const on = () => {
      tip.replaceChildren(el("b", { text: `${n(d.visitors)} visitor${d.visitors === 1 ? "" : "s"}` }), el("span", { text: `${n(d.pages)} pages read` }), el("span", { class: "muted", text: visitDay(d.day) }));
      tip.hidden = false;
      tip.style.left = Math.min(88, Math.max(8, (100 * mid) / W)) + "%";
    };
    const off = () => { tip.hidden = true; };
    g.addEventListener("pointerenter", on); g.addEventListener("pointerleave", off);
    g.addEventListener("focus", on); g.addEventListener("blur", off);
    pic.append(g);
    // Counted from today, so the newest day always has its label.
    if ((v.daily.length - 1 - i) % every === 0) {
      const last = i === v.daily.length - 1;
      const label = svg("text", { x: last ? W : mid, y: H - 6, "text-anchor": last ? "end" : "middle", class: "vaxis" });
      label.textContent = visitDay(d.day);
      pic.append(label);
    }
  });
  return el("div", { class: "card vchart" }, el("h3", { text: "Visitors per day" }), el("div", { class: "vplot" }, pic, tip),
    el("details", {}, el("summary", { text: "Show as a table" }), el("table", { class: "plain" },
      el("thead", {}, el("tr", {}, el("th", { text: "Day (UTC)" }), el("th", { class: "num", text: "Visitors" }), el("th", { class: "num", text: "Pages read" }))),
      el("tbody", {}, [...v.daily].reverse().map((d) => el("tr", {}, el("td", { text: visitDay(d.day) }), el("td", { class: "num", text: n(d.visitors) }), el("td", { class: "num", text: n(d.pages) })))))));
}
