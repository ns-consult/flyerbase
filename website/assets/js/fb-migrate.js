// The /migrate/ page: a strangler fig hero, the migration simulator, the loop
// guard walkthrough and the plan builder. Content is rendered by
// layouts/migrate/list.html from data/migrate.yaml; this script draws the
// simulator diagram and switches what is shown. With reduced motion nothing
// moves on its own: the diagram shows each stage as a still picture.

const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const NS = "http://www.w3.org/2000/svg";
const $ = (root, sel) => root.querySelector(sel);
const $$ = (root, sel) => Array.from(root.querySelectorAll(sel));

function svg(tag, attrs, parent, text) {
  const el = document.createElementNS(NS, tag);
  for (const k in attrs) el.setAttribute(k, attrs[k]);
  if (text != null) el.textContent = text;
  if (parent) parent.appendChild(el);
  return el;
}

// Calls show() when el is on screen and hide() when it is not.
function watch(el, show, hide) {
  if (!("IntersectionObserver" in window)) { show(); return; }
  new IntersectionObserver((entries) => {
    for (const e of entries) (e.isIntersecting ? show : hide)();
  }, { threshold: 0.15 }).observe(el);
}

// ---------------------------------------------------------------------------
// Hero: vines grow around the trunk, the trunk fades, repeat.

function fig(el) {
  if (reduce) { el.classList.add("is-done"); return; }
  let timer = null;
  const cycle = () => {
    el.classList.remove("is-playing");
    void el.getBoundingClientRect(); // restart the CSS animations
    el.classList.add("is-playing");
  };
  watch(el, () => {
    if (timer) return;
    cycle();
    timer = setInterval(cycle, 14000);
  }, () => { clearInterval(timer); timer = null; });
}

// ---------------------------------------------------------------------------
// Simulator.

const ORDER = ["auth", "data", "functions", "storage", "config"];
const COL = { auth: 480, data: 615, functions: 750, storage: 885, config: 1020 };
const W = 124, H = 70, FB_Y = 95, FLY_Y = 445, MID = 300;
// Share of client requests by kind. They add up to 1.
const MIX = { read: 0.42, write: 0.26, upload: 0.1, call: 0.1, auth: 0.07, config: 0.05 };
const STATE_LABEL = {
  record: "system of record", copy: "kept in step", canary: "taking over", split: "of record, by slice",
  idle: "no traffic yet", absent: "", off: "retired",
};

function sim(el, data) {
  const stages = data.stages;
  const services = {};
  data.services.forEach((s) => { services[s.id] = s; });
  const diagram = $(el, ".fm-diagram");
  const routes = {};   // id -> {path, len}
  const nodes = {};    // "fb.data" -> {g, label}
  const state = { stage: 0, slider: 0, rolledBack: false, saved: 0, playing: false, visible: false };

  // --- Draw -----------------------------------------------------------------
  const gLanes = svg("g", { class: "fm-lanes" }, diagram);
  const gRoutes = svg("g", { class: "fm-routes" }, diagram);
  const gNodes = svg("g", { class: "fm-nodes" }, diagram);
  const gPackets = svg("g", { class: "fm-packets" }, diagram);

  const laneFb = svg("g", { class: "fm-lane-box fm-lane-box--fb" }, gLanes);
  svg("rect", { x: 400, y: 40, width: 700, height: 172, rx: 18 }, laneFb);
  svg("text", { x: 416, y: 201 }, laneFb, "FIREBASE PROJECT");
  const laneFly = svg("g", { class: "fm-lane-box fm-lane-box--fly" }, gLanes);
  svg("rect", { x: 400, y: 392, width: 700, height: 174, rx: 18 }, laneFly);
  svg("text", { x: 416, y: 555 }, laneFly, "FLYERBASE ON YOUR KUBERNETES");

  function route(id, d, cls) {
    const path = svg("path", { d, class: "fm-route " + cls, fill: "none" }, gRoutes);
    routes[id] = { path, len: path.getTotalLength() };
  }
  for (const k of ORDER) {
    const cx = COL[k], x = cx - 34;
    route("old." + k, `M164,110 C230,110 250,62 320,62 L${cx - 14},62 Q${cx},62 ${cx},76 L${cx},${FB_Y}`, "fm-route--client");
    route("new.fb." + k, `M164,${MID} L300,${MID} C340,${MID} 340,236 380,236 L${x - 14},236 Q${x},236 ${x},222 L${x},${FB_Y + H}`, "fm-route--client");
    route("new.fly." + k, `M164,${MID} L300,${MID} C340,${MID} 340,364 380,364 L${x - 14},364 Q${x},364 ${x},378 L${x},${FLY_Y}`, "fm-route--client");
  }
  for (const k of ["data", "storage"]) {
    route("fwd." + k, `M${COL[k] + 8},${FB_Y + H} L${COL[k] + 8},${FLY_Y}`, "fm-route--fwd");
    route("rev." + k, `M${COL[k] + 36},${FLY_Y} L${COL[k] + 36},${FB_Y + H}`, "fm-route--rev");
  }
  route("exch.auth", `M488,${FB_Y + H} L488,${FLY_Y}`, "fm-route--auth");
  route("trig.fb", `M650,${FB_Y + H} Q682,202 715,${FB_Y + H}`, "fm-route--trig");
  route("trig.fly", `M650,${FLY_Y + H} Q682,552 715,${FLY_Y + H}`, "fm-route--trig");
  const exchLabel = svg("text", { x: 497, y: 304, class: "fm-note" }, gRoutes, "token exchange");

  const bridge = svg("g", { class: "fm-bridge" }, gNodes);
  svg("rect", { x: 575, y: 268, width: 372, height: 64, rx: 14 }, bridge);
  svg("text", { x: 765, y: 296, "text-anchor": "middle", class: "fm-node__title" }, bridge, "Bridge");
  const bridgeSub = svg("text", { x: 765, y: 314, "text-anchor": "middle", class: "fm-node__sub" }, bridge, "");

  function node(id, x, y, w, title, sub, svc) {
    const g = svg("g", { class: "fm-node", transform: `translate(${x} ${y})` }, gNodes);
    svg("rect", { width: w, height: H, rx: 12 }, g);
    const t = svg("text", { x: w / 2, y: 28, "text-anchor": "middle", class: "fm-node__title" }, g, title);
    const s = svg("text", { x: w / 2, y: 45, "text-anchor": "middle", class: "fm-node__sub" }, g, sub || "");
    const st = svg("text", { x: w / 2, y: 60, "text-anchor": "middle", class: "fm-node__state" }, g, "");
    if (svc) {
      g.classList.add("fm-node--svc");
      g.dataset.svc = svc;
      g.addEventListener("click", () => pickService(svc, true));
    }
    nodes[id] = { g, title: t, sub: s, state: st, cx: x + w / 2, cy: y + H / 2 };
  }
  node("old", 24, 75, 140, "Old builds", "", null);
  node("new", 24, 265, 140, "New builds", "", null);
  for (const k of ORDER) {
    node("fb." + k, COL[k] - W / 2, FB_Y, W, services[k].fb, "", k);
    node("fly." + k, COL[k] - W / 2, FLY_Y, W, services[k].fly, services[k].flySub, k);
  }
  const seam = svg("g", { class: "fm-seam" }, gNodes);
  svg("polygon", { points: "262,254 302,277 302,323 262,346 222,323 222,277" }, seam);
  svg("text", { x: 262, y: 297, "text-anchor": "middle", class: "fm-node__title" }, seam, "Seam");
  svg("text", { x: 262, y: 314, "text-anchor": "middle", class: "fm-node__sub" }, seam, "flags + edge");

  // --- Stage maths ----------------------------------------------------------
  // Resolves the current stage and slider into plain numbers (0 to 1).
  function resolve() {
    const s = stages[state.stage].sim;
    const v = (x) => (x === "s" ? state.slider : (x || 0)) / 100;
    return {
      sim: s,
      old: s.old / 100,
      read: v(s.data.read), write: v(s.data.write),
      upload: v(s.storage.to), call: v(s.functions.share), share: v(s.functions.share),
      direct: v(s.auth.direct), config: v(s.config.to),
      exchange: !!s.auth.exchange, dry: !!s.functions.dry,
      fwd: { data: !!s.data.fwd, storage: !!s.storage.fwd },
      rev: { data: !!s.data.rev, storage: !!s.storage.rev },
    };
  }

  // A node's state. Where the slider moves the system of record, the two
  // sides trade places as it goes from 0 to 100.
  function nodeState(k, side, c) {
    const s = c.sim[k];
    const driven = [s.write, s.to, s.direct, s.share].includes("s");
    if (!driven) return s[side];
    const fn = k === "functions";
    if (state.slider <= 0) return side === "fb" ? "record" : fn ? "idle" : "copy";
    if (state.slider >= 100) return side === "fly" ? "record" : fn ? "off" : "copy";
    return fn && side === "fly" ? "canary" : fn ? "record" : "split";
  }

  function recordLabel(k, c) {
    const s = c.sim[k];
    const moving = [s.write, s.to, s.direct, s.share].includes("s") && state.slider < 100;
    if (s.fly === "canary" && k === "functions") return state.slider >= 100 ? "Flyerbase" : state.slider <= 0 ? "Firebase" : "Both, by function";
    if (s.fly !== "record") return "Firebase";
    if (moving) return state.slider <= 0 ? "Firebase" : "Both, by slice";
    return "Flyerbase";
  }

  function render() {
    const c = resolve();
    const n = state.stage;
    const hasNew = c.old < 1;
    el.dataset.stage = n;

    // Tabs and panels.
    $$(el, ".fm-step").forEach((b, i) => {
      b.classList.toggle("is-active", i === n);
      b.classList.toggle("is-past", i < n);
      b.setAttribute("aria-selected", i === n ? "true" : "false");
      b.tabIndex = i === n ? 0 : -1;
    });
    $$(el, ".fm-stage").forEach((p, i) => p.classList.toggle("is-active", i === n));

    // Clients.
    nodes.old.title.textContent = n === 0 ? "Every build" : "Old builds";
    nodes.old.sub.textContent = n === 0 ? "talks to Firebase" : "no seam, Firebase only";
    nodes.old.state.textContent = Math.round(c.old * 100) + "% of clients";
    nodes.old.g.classList.toggle("is-absent", c.old === 0);
    nodes.new.sub.textContent = "routed by flags";
    nodes.new.state.textContent = Math.round((1 - c.old) * 100) + "% of clients";
    nodes.new.g.classList.toggle("is-absent", !hasNew);
    seam.classList.toggle("is-absent", !hasNew);

    // Service nodes.
    for (const k of ORDER) {
      for (const side of ["fb", "fly"]) {
        const nd = nodes[side + "." + k];
        const st = nodeState(k, side, c);
        nd.g.setAttribute("class", `fm-node fm-node--svc fm-node--${side} is-${st}${nd.g.classList.contains("is-picked") ? " is-picked" : ""}`);
        nd.state.textContent = STATE_LABEL[st];
      }
    }
    laneFly.classList.toggle("is-absent", n === 0);
    laneFb.classList.toggle("is-absent", ORDER.every((k) => c.sim[k].fb === "off"));
    nodes["fly.functions"].state.textContent = c.dry && state.slider <= 0 ? "dry runs only" : nodes["fly.functions"].state.textContent;

    // Bridge.
    const anyFwd = c.fwd.data || c.fwd.storage, anyRev = c.rev.data || c.rev.storage;
    bridge.setAttribute("class", "fm-bridge" + (anyFwd || anyRev ? " is-on" : n === 8 ? " is-off" : " is-absent"));
    bridgeSub.textContent = anyFwd && anyRev ? "both ways, echoes dropped"
      : anyFwd ? "forward, with backfill and parity"
      : n === 8 ? "switched off" : "not deployed yet";

    // Which routes carry traffic.
    const on = {};
    const toFly = { auth: c.direct, data: Math.max(c.read, c.write), functions: c.call, storage: c.upload, config: c.config };
    const toFb = { auth: 1 - c.direct, data: 1 - Math.min(c.read, c.write), functions: 1 - c.call, storage: 1 - c.upload, config: 1 - c.config };
    for (const k of ORDER) {
      on["old." + k] = c.old > 0;
      on["new.fb." + k] = hasNew && toFb[k] > 0;
      on["new.fly." + k] = hasNew && toFly[k] > 0;
    }
    for (const k of ["data", "storage"]) { on["fwd." + k] = c.fwd[k]; on["rev." + k] = c.rev[k]; }
    on["exch.auth"] = c.exchange && (c.direct < 1 || c.old > 0);
    on["trig.fb"] = c.share < 1 && c.sim.functions.fb !== "off";
    on["trig.fly"] = c.share > 0 || c.dry;
    for (const id in routes) routes[id].path.classList.toggle("is-on", !!on[id]);
    exchLabel.classList.toggle("is-on", on["exch.auth"]);

    // Slider and roll back.
    const sl = c.sim.slider;
    const wrap = $(el, ".fm-slider"), input = $(wrap, "input");
    wrap.classList.toggle("is-off", !sl);
    input.disabled = !sl;
    $(wrap, ".fm-slider__label").textContent = sl ? sl.label : "Nothing to move at this stage";
    input.value = sl ? state.slider : 0;
    $(wrap, "output").textContent = sl ? Math.round(state.slider) + "%" : "";
    const rb = $(el, '[data-act="rollback"]');
    rb.disabled = !sl;
    $(rb, "span").textContent = state.rolledBack ? "Roll forward" : "Roll back";
    rb.classList.toggle("is-back", state.rolledBack);

    // Meter.
    const fly = (1 - c.old) * (MIX.read * c.read + MIX.write * c.write + MIX.upload * c.upload +
      MIX.call * c.call + MIX.auth * c.direct + MIX.config * c.config);
    const pct = Math.round(fly * 100);
    $(el, ".fm-meter__fill").style.transform = `scaleX(${fly})`;
    $(el, ".fm-meter__fly").textContent = pct + "%";
    $(el, ".fm-meter__fb").textContent = 100 - pct + "%";

    // System of record.
    $$(el, ".fm-record li").forEach((li) => {
      const label = recordLabel(li.dataset.svc, c);
      const strong = $(li, "strong");
      if (strong.textContent !== label) strong.textContent = label;
      li.dataset.owner = label === "Firebase" ? "fb" : label === "Flyerbase" ? "fly" : "both";
    });
  }

  function setStage(n, fromUser) {
    n = Math.max(0, Math.min(stages.length - 1, n));
    if (fromUser) stop();
    state.stage = n;
    const sl = stages[n].sim.slider;
    state.slider = sl ? sl.value : 0;
    state.saved = state.slider;
    state.rolledBack = false;
    toast("");
    render();
  }

  // --- Controls -------------------------------------------------------------
  let toastTimer = null;
  function toast(msg) {
    const t = $(el, ".fm-toast");
    clearTimeout(toastTimer);
    t.textContent = msg;
    t.classList.toggle("is-on", !!msg);
    if (msg) toastTimer = setTimeout(() => t.classList.remove("is-on"), 9000);
  }

  let glide = null;
  function glideTo(target) {
    cancelAnimationFrame(glide);
    if (reduce) { state.slider = target; render(); return; }
    const from = state.slider, t0 = performance.now();
    const tick = (now) => {
      const p = Math.min(1, (now - t0) / 700);
      state.slider = from + (target - from) * (1 - Math.pow(1 - p, 3));
      render();
      if (p < 1) glide = requestAnimationFrame(tick);
    };
    glide = requestAnimationFrame(tick);
  }

  let playTimer = null;
  function stop() {
    state.playing = false;
    clearInterval(playTimer);
    const b = $(el, '[data-act="play"]');
    $(b, "span").textContent = "Play";
    $(b, "i").className = "fa-solid fa-play me-1";
  }
  function play() {
    if (state.playing) { stop(); return; }
    state.playing = true;
    const b = $(el, '[data-act="play"]');
    $(b, "span").textContent = "Pause";
    $(b, "i").className = "fa-solid fa-pause me-1";
    if (state.stage === stages.length - 1) setStage(0);
    playTimer = setInterval(() => {
      if (!state.visible) return;
      if (state.stage === stages.length - 1) { stop(); return; }
      setStage(state.stage + 1);
    }, 6500);
  }

  el.addEventListener("click", (e) => {
    const step = e.target.closest(".fm-step");
    if (step) { setStage(Number(step.dataset.stage), true); return; }
    const tab = e.target.closest(".fm-svc__tab");
    if (tab) { pickService(tab.dataset.svc, false); return; }
    const act = e.target.closest("[data-act]");
    if (!act) return;
    switch (act.dataset.act) {
      case "prev": setStage(state.stage - 1, true); break;
      case "next": setStage(state.stage + 1, true); break;
      case "play": play(); break;
      case "rollback":
        stop();
        if (state.rolledBack) {
          state.rolledBack = false;
          toast("Rolled forward again. The cohort is back where it was.");
          glideTo(state.saved);
        } else {
          state.saved = state.slider || state.saved;
          state.rolledBack = true;
          toast("Rolled back. " + stages[state.stage].rollback);
          glideTo(0);
        }
        break;
    }
  });
  $(el, ".fm-steps").addEventListener("keydown", (e) => {
    const d = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
    if (!d && e.key !== "Home" && e.key !== "End") return;
    e.preventDefault();
    setStage(e.key === "Home" ? 0 : e.key === "End" ? stages.length - 1 : state.stage + d, true);
    $(el, ".fm-step.is-active").focus();
  });
  $(el, ".fm-slider input").addEventListener("input", (e) => {
    stop();
    cancelAnimationFrame(glide);
    state.slider = Number(e.target.value);
    state.saved = state.slider;
    state.rolledBack = false;
    toast("");
    render();
  });

  function pickService(k, scroll) {
    $$(el, ".fm-svc__tab").forEach((t) => {
      const on = t.dataset.svc === k;
      t.classList.toggle("is-active", on);
      t.setAttribute("aria-selected", on ? "true" : "false");
    });
    $$(el, ".fm-svc__card").forEach((c) => c.classList.toggle("is-active", c.dataset.svc === k));
    for (const id in nodes) nodes[id].g.classList.toggle("is-picked", nodes[id].g.dataset.svc === k);
    if (scroll) {
      const card = $(el, ".fm-svc");
      const r = card.getBoundingClientRect();
      if (r.top > window.innerHeight - 120) card.scrollIntoView({ behavior: reduce ? "auto" : "smooth", block: "nearest" });
    }
  }

  // --- Packets --------------------------------------------------------------
  const packets = [];
  const MAX = 90;

  function send(routeId, kind, onArrive) {
    const r = routes[routeId];
    if (!r || packets.length >= MAX) return;
    const dot = svg("circle", { r: kind === "dry" ? 3.5 : 4, class: "fm-pkt fm-pkt--" + kind }, gPackets);
    packets.push({ r, dot, pos: 0, speed: routeId.startsWith("trig") ? 90 : 300 + Math.random() * 60, onArrive });
  }
  function pulse(id) {
    const g = nodes[id] && nodes[id].g;
    if (!g) return;
    g.classList.remove("is-hit");
    void g.getBoundingClientRect();
    g.classList.add("is-hit");
  }

  // A write or upload landed in Firebase.
  function landedFb(k, c, byBridge) {
    pulse("fb." + k);
    if (byBridge) return; // an echo: the forward bridge drops it
    let moved = false;
    if (k === "data") {
      moved = Math.random() < c.share;
      if (!moved && c.sim.functions.fb !== "off") send("trig.fb", "trig", () => pulse("fb.functions"));
    }
    if (c.fwd[k]) {
      send("fwd." + k, "fwd", () => {
        pulse("fly." + k);
        if (k !== "data") return;
        if (moved) send("trig.fly", "trig", () => pulse("fly.functions"));
        else if (c.dry) send("trig.fly", "dry", () => pulse("fly.functions"));
      });
    }
  }
  // A write or upload landed in Flyerbase.
  function landedFly(k, c) {
    pulse("fly." + k);
    if (k === "data") send("trig.fly", "trig", () => pulse("fly.functions"));
    if (c.rev[k]) send("rev." + k, "rev", () => landedFb(k, c, true));
  }

  function request(c) {
    let x = Math.random(), type = "read";
    for (const t in MIX) { if (x < MIX[t]) { type = t; break; } x -= MIX[t]; }
    const svc = { read: "data", write: "data", upload: "storage", call: "functions", auth: "auth", config: "config" }[type];
    const kind = type === "auth" ? "auth" : type === "write" || type === "upload" ? "write" : "read";
    const isWrite = kind === "write";
    const old = Math.random() < c.old;
    const fly = !old && Math.random() < c[type === "auth" ? "direct" : type];
    if (fly) {
      send("new.fly." + svc, kind, () => (isWrite ? landedFly(svc, c) : pulse("fly." + svc)));
      return;
    }
    send((old ? "old." : "new.fb.") + svc, kind, () => {
      if (isWrite) { landedFb(svc, c, false); return; }
      pulse("fb." + svc);
      // New builds swap their Firebase ID token for a Flyerbase token.
      if (type === "auth" && c.exchange && !old) send("exch.auth", "auth", () => pulse("fly.auth"));
    });
  }

  let last = 0, debt = 0, raf = null;
  function frame(now) {
    raf = requestAnimationFrame(frame);
    const dt = Math.min(0.05, (now - last) / 1000 || 0);
    last = now;
    debt += dt * 5.5; // requests per second
    if (debt >= 1) {
      const c = resolve();
      while (debt >= 1) { request(c); debt -= 1; }
    }
    for (let i = packets.length - 1; i >= 0; i--) {
      const p = packets[i];
      p.pos += p.speed * dt;
      if (p.pos >= p.r.len) {
        p.dot.remove();
        packets.splice(i, 1);
        if (p.onArrive) p.onArrive();
        continue;
      }
      const pt = p.r.path.getPointAtLength(p.pos);
      p.dot.setAttribute("transform", `translate(${pt.x.toFixed(1)} ${pt.y.toFixed(1)})`);
    }
  }
  function run() {
    if (reduce || raf || !state.visible || document.hidden) return;
    last = performance.now();
    raf = requestAnimationFrame(frame);
  }
  function pause() { cancelAnimationFrame(raf); raf = null; }
  watch(el, () => { state.visible = true; run(); }, () => { state.visible = false; pause(); });
  document.addEventListener("visibilitychange", () => (document.hidden ? pause() : run()));

  el.classList.add("is-live");
  pickService("data", false);
  const m = /[?&]stage=(\d)/.exec(location.search);
  setStage(m ? Number(m[1]) : 0);
}

// ---------------------------------------------------------------------------
// Loop guard: three scenarios whose messages appear one after another.

function loop(el) {
  let visible = false;
  const start = () => {
    if (reduce) return;
    el.classList.add("is-armed");
    const scn = $(el, ".fm-scn.is-active");
    $$(el, ".fm-scn").forEach((s) => s.classList.remove("is-playing"));
    void scn.getBoundingClientRect();
    scn.classList.add("is-playing");
  };
  el.addEventListener("click", (e) => {
    const tab = e.target.closest(".fm-loop__tab");
    if (tab) {
      $$(el, ".fm-loop__tab").forEach((t) => {
        const on = t === tab;
        t.classList.toggle("is-active", on);
        t.setAttribute("aria-selected", on ? "true" : "false");
      });
      $$(el, ".fm-scn").forEach((s) => s.classList.toggle("is-active", s.dataset.scn === tab.dataset.scn));
      start();
    } else if (e.target.closest('[data-act="replay"]')) {
      start();
    }
  });
  watch(el, () => { if (!visible) { visible = true; start(); } }, () => {});
}

// ---------------------------------------------------------------------------
// Plan builder: keeps the steps whose products are ticked.

function plan(el) {
  const form = $(el, "form");
  const tasks = $$(el, ".fm-task");
  const count = $(el, ".fm-plan__count");
  const update = () => {
    const on = new Set(["always"]);
    $$(form, "input:checked").forEach((i) => on.add(i.name));
    const stagesUsed = new Set();
    let n = 0;
    for (const t of tasks) {
      const show = t.dataset.needs.split(" ").some((x) => on.has(x));
      t.hidden = !show;
      if (show) { n++; stagesUsed.add(t.dataset.stage); }
    }
    const kit = tasks.filter((t) => !t.hidden && t.dataset.state === "kit").length;
    count.innerHTML = `<strong>${n}</strong> steps across <strong>${stagesUsed.size}</strong> stages, <strong>${kit}</strong> of them waiting on the bridge kit`;
  };
  form.addEventListener("change", update);
  form.addEventListener("submit", (e) => e.preventDefault());
  update();

  const btn = $(el, '[data-act="copy"]');
  btn.addEventListener("click", async () => {
    const lines = ["# Firebase to Flyerbase migration plan", ""];
    let stage = null;
    for (const t of tasks) {
      if (t.hidden) continue;
      if (t.dataset.stage !== stage) {
        stage = t.dataset.stage;
        lines.push(`## Stage ${stage}: ${t.dataset.stageName}`, "");
      }
      lines.push(`- [ ] ${$(t, ".fm-task__text").textContent.trim()} (${$(t, ".fm-state").textContent.trim()})`);
      const next = tasks.slice(tasks.indexOf(t) + 1).find((x) => !x.hidden);
      if (!next || next.dataset.stage !== stage) lines.push("");
    }
    const text = lines.join("\n");
    const label = $(btn, "span");
    try {
      await navigator.clipboard.writeText(text);
      label.textContent = "Copied";
    } catch (err) {
      label.textContent = "Copy failed";
    }
    setTimeout(() => { label.textContent = "Copy as Markdown"; }, 2000);
  });
}

// ---------------------------------------------------------------------------

function init() {
  const data = JSON.parse(document.getElementById("fm-data").textContent);
  const run = { fig, sim: (el) => sim(el, data), loop, plan };
  $$(document, "[data-fm]").forEach((el) => {
    try { run[el.dataset.fm](el); } catch (err) { console.error("fb-migrate:", el.dataset.fm, err); }
  });
  // Cards rise as they scroll into view.
  if (!reduce && "IntersectionObserver" in window) {
    const io = new IntersectionObserver((entries) => {
      entries.forEach((e) => { if (e.isIntersecting) { e.target.classList.add("is-in"); io.unobserve(e.target); } });
    }, { threshold: 0.2 });
    $$(document, ".fm-rise").forEach((c, i) => { c.style.transitionDelay = (i % 3) * 90 + "ms"; c.classList.add("is-waiting"); io.observe(c); });
  }
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
else init();
