// Landing page animations. Each widget is an element with data-anim="<name>".
// A widget starts when it scrolls into view and pauses when it leaves. When
// the visitor prefers reduced motion, every widget shows a still final frame.

const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const $ = (root, sel) => root.querySelector(sel);
const $$ = (root, sel) => Array.from(root.querySelectorAll(sel));

// A widget's loop awaits `gate()` between steps; the gate is closed while the
// widget is off screen, so loops pause in place instead of burning CPU.
function makeGate() {
  let open = false;
  let waiters = [];
  return {
    get open() { return open; },
    set(v) {
      open = v;
      if (v) { waiters.forEach((w) => w()); waiters = []; }
    },
    wait() { return open ? Promise.resolve() : new Promise((r) => waiters.push(r)); },
  };
}

async function step(gate, ms) {
  await gate.wait();
  await sleep(ms);
  await gate.wait();
}

const widgets = {
  // 1. Paper plane flight path, then the tagline appears word by word.
  hero(el) {
    const flight = el.querySelector("#fb-plane-flight");
    if (reduce || !flight || !flight.beginElement) {
      el.classList.add("is-done");
      const svg = el.querySelector(".fb-flight");
      if (svg && svg.pauseAnimations) { svg.pauseAnimations(); svg.setCurrentTime(1.2); }
      const plane = el.querySelector("#fb-plane");
      if (plane) plane.setAttribute("transform", "translate(400 92) rotate(-50)");
      return {};
    }
    let started = false;
    return {
      show() {
        if (started) return;
        started = true;
        el.classList.add("is-playing");
        flight.beginElement();
        setTimeout(() => el.classList.add("is-done"), 2300);
      },
    };
  },

  // 2. One write, many consumers: SMIL animations in the SVG.
  fanout(el) {
    const svg = el.querySelector("svg");
    if (reduce) { svg.pauseAnimations(); svg.setCurrentTime(2.0); el.classList.add("is-still"); return {}; }
    svg.pauseAnimations();
    return { show: () => svg.unpauseAnimations(), hide: () => svg.pauseAnimations() };
  },

  // 3. Live log ticker of CloudEvents.
  ticker(el, gate) {
    const list = $(el, ".fb-ticker__list");
    const seqEl = $(el, ".fb-ticker__seq b");
    const events = [
      ["object.v1.finalized", "storage/flyers/f42.jpg"],
      ["agent.v1.step", "agents/extractor"],
      ["document.v1.created", "documents/events/e7"],
      ["agent.v1.step", "agents/checker"],
      ["document.v1.updated", "documents/events/e7"],
      ["approval.v1.requested", "approvals/a3"],
      ["approval.v1.granted", "approvals/a3"],
      ["document.v1.updated", "documents/events/e7"],
      ["tool.v1.called", "agents/publisher"],
      ["relationship.v1.written", "fga/flyers/f42"],
      ["document.v1.created", "documents/flyers/f43"],
      ["decision.v1.diverged", "rules/r9"],
    ];
    let seq = 1041;
    let i = 0;
    const push = (animate) => {
      const [type, subject] = events[i++ % events.length];
      seq += 1;
      const li = document.createElement("li");
      if (animate) li.className = "is-new";
      li.innerHTML = `<span class="s">${seq}</span><span class="t">${type}</span><span class="j">${subject}</span>`;
      list.prepend(li);
      while (list.children.length > 9) list.lastElementChild.remove();
      seqEl.textContent = seq;
    };
    for (let k = 0; k < 7; k++) push(false);
    if (reduce) return {};
    (async () => { for (;;) { await step(gate, 1100); push(true); } })();
    return {};
  },

  // 4. Flyer triage: scan, extract, check, flag, approve, publish.
  triage(el, gate) {
    const fields = $$(el, ".fb-fields dd");
    const status = $(el, ".fb-triage__status");
    const fill = (on) => fields.forEach((d) => { d.textContent = on ? d.dataset.v : ""; d.classList.toggle("is-on", on); });
    if (reduce) { el.dataset.step = "6"; fill(true); status.textContent = "done"; return {}; }
    (async () => {
      for (;;) {
        el.dataset.step = "0"; fill(false); status.textContent = "";
        await step(gate, 700);
        el.dataset.step = "1"; status.textContent = "reading…";
        await step(gate, 1600);
        for (const d of fields) { d.textContent = d.dataset.v; d.classList.add("is-on"); await step(gate, 380); }
        status.textContent = "done";
        el.dataset.step = "2"; await step(gate, 900);
        el.dataset.step = "3"; await step(gate, 1200);
        el.dataset.step = "4"; await step(gate, 1700);
        el.dataset.step = "5"; await step(gate, 450);
        el.dataset.step = "6"; await step(gate, 2600);
      }
    })();
    return {};
  },

  // 5. Rules gate: requests fly at the Cedar shield; allowed ones pass,
  //    denied ones bounce, and the deciding policy lights up.
  gate(el, gate) {
    const lane = $(el, ".fb-gate__lane");
    const rules = $$(el, "[data-rule]");
    const okB = $(el, ".fb-gate__verdicts .ok b");
    const noB = $(el, ".fb-gate__verdicts .no b");
    const reqs = [
      { who: "visitor", what: "read flyers/f42", ok: true, rule: 1 },
      { who: "nick", what: "write events/e7", ok: true, rule: 2 },
      { who: "agent:publisher", what: "publish events/e7", ok: false, rule: 3 },
      { who: "anonymous", what: "write flyers/f9", ok: false, rule: 4 },
      { who: "agent:extractor", what: "write events/e8", ok: true, rule: 2 },
      { who: "nick", what: "read events/e7", ok: true, rule: 1 },
    ];
    let ok = 0;
    let no = 0;
    const light = (n) => rules.forEach((r) => {
      r.classList.toggle("is-hit", +r.dataset.rule === n);
      r.classList.toggle("is-deny", +r.dataset.rule === n && (n === 3 || n === 4));
    });
    if (reduce) {
      light(3); okB.textContent = 4; noB.textContent = 2;
      const pill = document.createElement("div");
      pill.className = "fb-req is-no";
      pill.innerHTML = "<b>agent:publisher</b> publish events/e7";
      lane.appendChild(pill);
      return {};
    }
    (async () => {
      let i = 0;
      for (;;) {
        const r = reqs[i++ % reqs.length];
        const pill = document.createElement("div");
        pill.className = "fb-req";
        pill.innerHTML = `<b>${r.who}</b> ${r.what}`;
        lane.appendChild(pill);
        const w = lane.clientWidth;
        const mid = w / 2 - pill.offsetWidth - 40;
        const end = w - pill.offsetWidth - 24;
        const frames = r.ok
          ? [{ transform: "translateX(0)", opacity: 0 }, { transform: `translateX(${mid}px)`, opacity: 1, offset: 0.4 },
             { transform: `translateX(${end}px)`, opacity: 1, offset: 0.85 }, { transform: `translateX(${end}px)`, opacity: 0 }]
          : [{ transform: "translateX(0)", opacity: 0 }, { transform: `translateX(${mid}px)`, opacity: 1, offset: 0.45 },
             { transform: `translateX(${mid * 0.2}px) rotate(-6deg)`, opacity: 1, offset: 0.85 }, { transform: `translateX(${mid * 0.1}px) rotate(-8deg)`, opacity: 0 }];
        const anim = pill.animate(frames, { duration: 2600, easing: "ease-in-out" });
        await step(gate, 1050);
        pill.classList.add(r.ok ? "is-ok" : "is-no");
        lane.classList.remove("is-ok", "is-no");
        void lane.offsetWidth;
        lane.classList.add(r.ok ? "is-ok" : "is-no");
        light(r.rule);
        if (r.ok) okB.textContent = ++ok; else noB.textContent = ++no;
        await anim.finished.catch(() => {});
        pill.remove();
        await step(gate, 350);
      }
    })();
    return {
      hide: () => lane.getAnimations({ subtree: true }).forEach((a) => a.pause()),
      show: () => lane.getAnimations({ subtree: true }).forEach((a) => a.play()),
    };
  },

  // 6. Canary: 5%, 25%, 50%, 100% with an error-rate chart. Every other run
  //    spikes and rolls back automatically.
  canary(el, gate) {
    const cand = $(el, ".fb-canary__cand");
    const stable = $(el, ".fb-canary__stable");
    const pct = $(el, ".fb-canary__cand span");
    const steps = $$(el, ".fb-canary__steps span");
    const line = $(el, "polyline.err");
    const log = $(el, ".fb-canary__log");
    const rev = $(el, ".fb-rev--cand b");
    let pts = [];
    const plot = (v) => {
      pts.push(v);
      if (pts.length > 40) pts.shift();
      line.setAttribute("points", pts.map((p, i) => `${(i * 400) / 39},${80 - p * 50}`).join(" "));
    };
    const set = (w) => {
      cand.style.width = `${w}%`;
      stable.style.width = `${100 - w}%`;
      pct.textContent = `${w}%`;
      steps.forEach((s) => s.classList.toggle("is-on", +s.dataset.w <= w && w > 0));
    };
    const say = (t, cls) => { log.textContent = t; log.className = `fb-canary__log ${cls || ""}`; };
    if (reduce) {
      set(25); for (let i = 0; i < 40; i++) plot(i > 30 ? 1.25 : 0.15);
      el.classList.add("is-bad"); say("revision.v1.rolledBack  r13: error rate 2.4% > 1%", "bad"); return {};
    }
    (async () => {
      let n = 13;
      let bad = false;
      for (;;) {
        rev.textContent = `r${n}`;
        el.classList.remove("is-bad", "is-good");
        set(0); pts = []; plot(0.1);
        say(`rollout.v1.started  r${n - 1} → r${n}`);
        await step(gate, 900);
        for (const w of [5, 25, 50, 100]) {
          set(w);
          say(`rollout.v1.progressed  weight ${w}%`);
          for (let k = 0; k < 6; k++) {
            const spike = bad && w === 50 && k > 1;
            plot(spike ? 1.1 + Math.random() * 0.3 : 0.1 + Math.random() * 0.15);
            await step(gate, 200);
            if (spike && k === 4) break;
          }
          if (bad && w === 50) {
            el.classList.add("is-bad");
            say(`revision.v1.rolledBack  r${n}: error rate 2.4% > 1%`, "bad");
            set(0);
            await step(gate, 2400);
            break;
          }
        }
        if (!bad) {
          el.classList.add("is-good");
          say(`revision.v1.promoted  r${n} is stable`, "good");
          await step(gate, 2000);
          n += 1;
          $(el, ".fb-rev--stable b").textContent = `r${n - 1}`;
        }
        bad = !bad;
      }
    })();
    return {};
  },

  // 7. Compute scales to zero while state stays; an event wakes it.
  split(el, gate) {
    const pods = $$(el, ".fb-pod");
    const count = $(el, ".fb-split__count b");
    const setUp = (k) => { pods.forEach((p, i) => p.classList.toggle("is-off", i >= k)); count.textContent = k; };
    if (reduce) { setUp(0); el.dataset.phase = "zero"; return {}; }
    (async () => {
      for (;;) {
        el.dataset.phase = "up"; setUp(4);
        await step(gate, 1800);
        el.dataset.phase = "idle";
        for (let k = 3; k >= 0; k--) { setUp(k); await step(gate, 450); }
        el.dataset.phase = "zero";
        await step(gate, 1800);
        el.dataset.phase = "event";
        await step(gate, 900);
        for (let k = 1; k <= 4; k++) { setUp(k); await step(gate, 220); }
      }
    })();
    return {};
  },

  // 8. Authority funnel: CSS transitions, started once.
  funnel(el) {
    if (reduce) { el.classList.add("is-on"); return {}; }
    return { show: () => el.classList.add("is-on") };
  },

  // 9. Replay: rewind the log to zero, then rebuild the projection.
  replay(el, gate) {
    const body = $(el, "tbody");
    const evWrap = $(el, ".fb-replay__events");
    const head = $(el, ".fb-replay__head");
    const mode = $(el, ".fb-replay__mode span");
    const icon = $(el, ".fb-replay__mode i");
    const log = [
      ["e1", "Night Market", "draft"], ["e2", "Jazz on the Pier", "draft"], ["e1", null, "flagged"],
      ["e3", "Food Truck Friday", "draft"], ["e1", null, "approved"], ["e2", null, "published"],
      ["e1", null, "published"], ["e4", "Open Studios", "draft"], ["e3", null, "published"],
    ];
    log.forEach((_, i) => { const b = document.createElement("span"); b.textContent = i + 1; evWrap.appendChild(b); });
    const blocks = $$(evWrap, "span");
    let shown = new Set();
    const render = (upto) => {
      const rows = new Map();
      log.slice(0, upto).forEach(([id, title, st]) => rows.set(id, { title: title || rows.get(id).title, st }));
      body.innerHTML = Array.from(rows, ([id, r]) => {
        const cls = shown.has(`${id}:${r.st}`) ? "" : ' class="is-new"';
        return `<tr${cls}><td>${id}</td><td>${r.title}</td><td><span class="st st--${r.st}">${r.st}</span></td></tr>`;
      }).join("");
      shown = new Set(Array.from(rows, ([id, r]) => `${id}:${r.st}`));
      blocks.forEach((b, i) => b.classList.toggle("is-applied", i < upto));
      head.style.left = `${(upto / log.length) * 100}%`;
    };
    render(log.length);
    if (reduce) return {};
    (async () => {
      for (;;) {
        el.dataset.mode = "live"; icon.className = "fa-solid fa-circle-check"; mode.textContent = "projection up to date";
        await step(gate, 2200);
        el.dataset.mode = "rewind"; icon.className = "fa-solid fa-backward"; mode.textContent = "rewinding to seq 0";
        for (let i = log.length; i >= 0; i--) { render(i); await step(gate, 120); }
        mode.textContent = "projection dropped"; await step(gate, 700);
        el.dataset.mode = "replay"; icon.className = "fa-solid fa-play"; mode.textContent = "replaying the log";
        for (let i = 1; i <= log.length; i++) { render(i); blocks[i - 1].classList.add("is-hot"); await step(gate, 420); blocks[i - 1].classList.remove("is-hot"); }
      }
    })();
    return {};
  },

  // 10. CNCF constellation: lines draw in on scroll (CSS), stars twinkle.
  constellation(el) {
    if (reduce) { el.classList.add("is-on"); return {}; }
    return { show: () => el.classList.add("is-on") };
  },
};

function init() {
  const io = "IntersectionObserver" in window ? new IntersectionObserver((entries) => {
    entries.forEach((e) => {
      const w = e.target._fb;
      if (!w) return;
      w.gate.set(e.isIntersecting);
      if (e.isIntersecting && w.api.show) w.api.show();
      if (!e.isIntersecting && w.api.hide) w.api.hide();
    });
  }, { threshold: 0.2 }) : null;

  document.querySelectorAll("[data-anim]").forEach((el) => {
    const make = widgets[el.dataset.anim];
    if (!make) return;
    const gate = makeGate();
    let api = {};
    try { api = make(el, gate) || {}; } catch (err) { console.warn("fb-anim", el.dataset.anim, err); return; }
    el._fb = { gate, api };
    if (io) io.observe(el); else { gate.set(true); if (api.show) api.show(); }
  });

  // Hidden tab: pause everything.
  document.addEventListener("visibilitychange", () => {
    document.querySelectorAll("[data-anim]").forEach((el) => {
      if (!el._fb) return;
      if (document.hidden) { el._fb.gate.set(false); if (el._fb.api.hide) el._fb.api.hide(); }
    });
    if (!document.hidden && io) {
      document.querySelectorAll("[data-anim]").forEach((el) => { if (el._fb) { io.unobserve(el); io.observe(el); } });
    }
  });
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
else init();
