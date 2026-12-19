// The /compare/ page. layouts/compare/list.html renders the map, the whole
// matrix and one side-by-side panel per alternative; this script shows one
// alternative at a time, links the matrix marks to the panel rows, and plays
// the map and the cards once they are on screen. With reduced motion the
// map and cards are shown in their final state.

const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const $ = (root, sel) => root.querySelector(sel);
const $$ = (root, sel) => Array.from(root.querySelectorAll(sel));

function onScreen(el, fn, threshold = 0.2) {
  if (!("IntersectionObserver" in window)) { fn(); return; }
  const io = new IntersectionObserver((entries) => {
    if (entries.some((e) => e.isIntersecting)) { io.disconnect(); fn(); }
  }, { threshold });
  io.observe(el);
}

// Hero map: the dots drift in from the middle, then Flyerbase glows.
function map(el) {
  if (reduce) { el.classList.add("is-done"); return; }
  el.classList.add("is-waiting");
  onScreen(el, () => {
    el.classList.add("is-playing");
    setTimeout(() => el.classList.add("is-done"), 2600);
  });
}

// The matrix: tabs pick the alternative; marks jump to the panel row.
function matrix(root) {
  root.classList.add("is-js");
  const tabs = $$(root, ".fc-pick");
  const panels = $$(root, ".fc-panel");
  const cells = $$(root, "[data-alt]:not(.fc-pick):not(.fc-panel):not(.fc-mark)");

  const select = (key, focus) => {
    tabs.forEach((t) => {
      const on = t.dataset.alt === key;
      t.classList.toggle("is-active", on);
      t.setAttribute("aria-selected", on ? "true" : "false");
      t.tabIndex = on ? 0 : -1;
      if (on && focus) t.focus();
    });
    panels.forEach((p) => {
      const on = p.dataset.alt === key;
      p.hidden = !on;
      if (on && !reduce) {
        p.classList.remove("is-in");
        void p.offsetWidth; // restart the row animation
        p.classList.add("is-in");
      }
    });
    cells.forEach((c) => c.classList.toggle("is-sel", c.dataset.alt === key));
    root.dataset.sel = key;
  };

  tabs.forEach((t, i) => {
    t.addEventListener("click", () => select(t.dataset.alt));
    t.addEventListener("keydown", (e) => {
      let j = null;
      if (e.key === "ArrowRight") j = (i + 1) % tabs.length;
      else if (e.key === "ArrowLeft") j = (i - 1 + tabs.length) % tabs.length;
      else if (e.key === "Home") j = 0;
      else if (e.key === "End") j = tabs.length - 1;
      if (j === null) return;
      e.preventDefault();
      select(tabs[j].dataset.alt, true);
    });
  });

  // A mark selects its column and points at its row in the panel below.
  $$(root, ".fc-mark[data-row]").forEach((m) => {
    m.addEventListener("click", () => {
      select(m.dataset.alt);
      const panel = $(root, `.fc-panel[data-alt="${m.dataset.alt}"]`);
      const row = panel && $(panel, `.fc-vs__row[data-row="${m.dataset.row}"]`);
      if (!row) return;
      $$(root, ".fc-vs__row.is-hit").forEach((r) => r.classList.remove("is-hit"));
      row.classList.add("is-hit");
      row.scrollIntoView({ behavior: reduce ? "auto" : "smooth", block: "center" });
      setTimeout(() => row.classList.remove("is-hit"), 2400);
    });
  });

  select(tabs[0].dataset.alt);

  // The marks pop in column by column the first time the table is seen.
  const table = $(root, ".fc-table");
  if (!reduce && table) {
    table.classList.add("is-waiting");
    onScreen(table, () => table.classList.add("is-in"), 0.25);
  }
}

function rise() {
  const cards = $$(document, ".fc-rise");
  if (reduce || !("IntersectionObserver" in window)) return;
  const io = new IntersectionObserver((entries) => {
    for (const e of entries) if (e.isIntersecting) { e.target.classList.add("is-in"); io.unobserve(e.target); }
  }, { threshold: 0.15 });
  cards.forEach((c, i) => { c.style.transitionDelay = (i % 3) * 90 + "ms"; c.classList.add("is-waiting"); io.observe(c); });
}

const mapEl = $(document, '[data-fc="map"]');
if (mapEl) map(mapEl);
const matrixEl = $(document, '[data-fc="matrix"]');
if (matrixEl) matrix(matrixEl);
rise();
