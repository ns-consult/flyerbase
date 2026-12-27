// The map on /roadmap/ (layouts/_partials/roadmap-map.html). The page is
// whole without this script. It names the green squares, and keeps the tasks
// that agents work live, from the public feed of the shared problems desk
// (docs/problems.md, "The live feed").

const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const QUIET = 45000; // the feed says something every 15 seconds

// What a visitor reads for each state of a task.
const STATES = {
  "waiting-for-lock": "Its tests aren't locked yet",
  open: "Ready for an agent",
  leased: "An agent is on it",
  checking: "Being checked",
  verified: "Passed, waiting to be merged",
  beta: "On beta, waiting for a release",
  merged: "Built",
  closed: "Closed",
};

// The names of people's own agents, as on the board (internal/deskui/ui/shared/common.js).
// TestSameNames in internal/deskui keeps the two alike.
const FLOCKS = [
  { is: /^claude/, maker: "Claude", birds: ["Heron", "Wren", "Finch", "Plover", "Lark", "Starling", "Dove", "Sparrow", "Thrush", "Oriole", "Warbler", "Avocet", "Egret", "Linnet", "Siskin", "Bunting"] },
  { is: /^(antigravity|gemini)/, maker: "Antigravity", birds: ["Kestrel", "Osprey", "Falcon", "Harrier", "Kite", "Buzzard", "Hawk", "Eagle", "Owl", "Peregrine", "Condor", "Goshawk"] },
  { is: /./, maker: "", birds: ["Puffin", "Tern", "Gannet", "Petrel", "Cormorant", "Curlew", "Sandpiper", "Pelican", "Albatross", "Skua", "Gull", "Grebe", "Dunlin", "Turnstone"] },
];

function agentParts(id) {
  const m = /^client:([^:]+):(.+)$/.exec(id || "");
  if (!m) return null;
  const [, base, n] = /^(.*?)(?:-(\d+))?$/.exec(m[1]), flock = FLOCKS.find((f) => f.is.test(base)), size = flock.birds.length;
  // Another maker's client starts by its name too: many of them share a list.
  let start = 0;
  for (const c of flock.maker ? m[2] : base + m[2]) start = (start * 31 + c.charCodeAt(0)) % size;
  const at = Math.max(0, Number(n || 1) - 1), round = Math.floor(at / size);
  return { name: flock.birds[(start + at) % size] + (round ? ` ${round + 1}` : ""), maker: flock.maker || base, client: m[1], of: m[2] };
}

function start(root) {
  const rows = root.querySelector(".fr-rows");
  const say = root.querySelector("[data-say]");
  const live = root.querySelector("[data-live]");
  const checker = root.querySelector("[data-checker]");
  const built = root.querySelector("[data-built]");
  const count = root.querySelector("[data-tasks]");

  // While it names a square, the line stays in view over the rows.
  const hint = say.textContent;
  const name = (e) => {
    const sq = e.target.closest(".fr-done");
    say.textContent = sq ? sq.textContent : hint;
    say.classList.toggle("is-naming", !!sq);
  };
  rows.addEventListener("pointerover", name);
  rows.addEventListener("click", name);
  rows.addEventListener("pointerleave", (e) => { if (e.pointerType === "mouse") name({ target: root }); });

  // tile finds a task's tile, or makes one for a task that is newer than
  // this page.
  const tile = (id) => {
    const found = root.querySelector(`[data-task="${CSS.escape(id)}"]`);
    if (found) return found;
    const row = root.querySelector('[data-phase="desk"]');
    const li = document.createElement("li"), a = document.createElement("a");
    li.className = "fr-tile fr-tile--task";
    li.dataset.task = id;
    a.href = `${root.dataset.board}&task=${encodeURIComponent(id)}`;
    const title = document.createElement("b");
    title.textContent = id[0].toUpperCase() + id.slice(1).replace(/-/g, " ");
    a.append(title, document.createElement("small"));
    li.append(a);
    row.querySelector("ul").append(li);
    row.hidden = false;
    return li;
  };

  const show = (feed) => {
    const tasks = feed.tasks || {}, on = feed.checking;
    let done = 0, left = 0;
    for (const [id, t] of Object.entries(tasks)) {
      const li = tile(id);
      const checking = on && on.task === id;
      // Where finished work collects on a branch, it is built once a release
      // brings it to main.
      const beta = t.state === "merged" && !!feed.branch && !t.released;
      if (t.state === "merged" && !beta) done++;
      else if (t.state !== "closed") left++;
      const state = beta ? "beta" : t.state;
      let text = STATES[state] || state;
      if (t.state === "leased" && t.by && t.by.agent) {
        const bird = agentParts(t.by.agent);
        text = `${bird ? bird.name : t.by.agent.replace(/^agent:/, "")} is on it`;
      } else if (checking && on.for === "card") {
        text = "Its tests are being tried";
      }
      const moved = li.dataset.state && li.dataset.state !== state;
      li.dataset.state = state;
      li.classList.toggle("is-busy", !!checking || t.state === "leased" || t.state === "checking");
      li.querySelector("small").textContent = text;
      if (moved && !reduce) {
        li.classList.remove("is-moved");
        void li.offsetWidth; // restart the animation
        li.classList.add("is-moved");
      }
    }
    built.textContent = Number(built.dataset.built) + done;
    count.textContent = left;
    checker.hidden = !on;
    if (on) {
      const title = tile(on.task).querySelector("b").textContent;
      const step = on.for === "card" && on.steps > 0 ? `, run ${on.step} of ${on.steps}` : "";
      checker.textContent = on.for === "card"
        ? `Right now the checker is trying the tests of “${title}”${step}.`
        : `Right now the checker is checking the work on “${title}”.`;
    }
  };

  // The feed is open only while the map is on screen: how many can be open at
  // once is limited. A tile keeps its last known state without it.
  let source = null, timer = 0, fails = 0, seen = false, visible = false;
  const status = (on) => {
    root.classList.toggle("is-live", on);
    live.textContent = on ? "Live" : seen ? "Reconnecting" : "Tasks on the live board";
  };
  const close = () => {
    clearTimeout(timer);
    if (source) source.close();
    source = null;
  };
  const again = () => {
    close();
    status(false);
    // Longer after each failure, and not in step with every other page.
    timer = setTimeout(open, Math.min(60000, 1000 * 2 ** fails++) * (0.5 + Math.random()));
  };
  const heard = () => {
    clearTimeout(timer);
    timer = setTimeout(again, QUIET);
    fails = 0;
    seen = true;
    status(true);
  };
  function open() {
    close();
    source = new EventSource(root.dataset.feed);
    timer = setTimeout(again, QUIET);
    source.onerror = again;
    source.addEventListener("sync", heard);
    for (const kind of ["snapshot", "change"]) {
      source.addEventListener(kind, (e) => {
        heard();
        const data = JSON.parse(e.data);
        const doc = kind === "snapshot" ? (data.documents || [])[0] : data;
        if (doc && doc.data) show(doc.data);
      });
    }
  }
  const follow = () => {
    const want = visible && !document.hidden;
    if (want && !source) open();
    else if (!want) close();
  };
  new IntersectionObserver((entries) => {
    visible = entries[entries.length - 1].isIntersecting;
    follow();
  }).observe(root);
  document.addEventListener("visibilitychange", follow);
}

const root = document.querySelector(".fr[data-feed]");
if (root && "IntersectionObserver" in window && "EventSource" in window) start(root);
