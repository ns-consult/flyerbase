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
  { is: /^grok/, maker: "Grok", birds: ["Raven", "Magpie", "Jay", "Rook", "Jackdaw", "Crow", "Chough", "Nutcracker", "Treepie", "Currawong"] },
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

// What each agent does, as the board says it.
const DOING = {
  "writing-tests": "writes the tests of", attacking: "tries to cheat the tests of", working: "writes the change for", reading: "reviews the change for",
  judging: "judges an objection to", "judging-split": "looks at the parts of",
};
const STATE_NEWS = { merged: "went out in a release", beta: "got onto beta", verified: "passed every check", checking: "was handed in", open: "is ready for an agent", "waiting-for-lock": "got its tests" };
const LINES = 4; // so that the page's top fits a phone

const agentName = (id) => { const bird = agentParts(id); return bird ? bird.name : (id || "an agent").replace(/^agent:/, ""); };

// ago is roughly how long ago something was.
function ago(at) {
  const m = Math.max(0, Math.round((Date.now() - new Date(at)) / 60000));
  return m < 1 ? "just now" : m < 60 ? `${m} minute${m > 1 ? "s" : ""} ago` : m < 2880 ? `${Math.round(m / 60)} hour${m >= 90 ? "s" : ""} ago` : `${Math.round(m / 1440)} days ago`;
}

// atWork is who does what right now: [{who, does, task, more}].
function atWork(feed) {
  const list = [];
  for (const a of Object.values(feed.agents || {})) if (a.task && DOING[a.doing]) list.push({ who: agentName(a.agent), does: DOING[a.doing], task: a.task });
  // Whoever holds a task counts even if the feed doesn't tell of the agent.
  for (const [task, t] of Object.entries(feed.tasks || {})) {
    if (t.state === "leased" && t.by && !list.some((x) => x.task === task && x.does === DOING.working)) list.push({ who: agentName(t.by.agent), does: DOING.working, task });
  }
  return list;
}

// The checker is on more than one task at once; an older feed names only one.
const checksOf = (feed) => feed.checks && feed.checks.length ? feed.checks : feed.checking ? [feed.checking] : [];

function start(root) {
  const work = document.querySelector("[data-work]"), counts = document.querySelector("[data-counts]");
  const rows = root.querySelector(".fr-rows");
  const say = root.querySelector("[data-say]");
  const live = root.querySelector("[data-live]");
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

  // line says one thing that goes on, with a link to its task on the board.
  const line = (before, task, after) => {
    const li = document.createElement("li"), a = document.createElement("a");
    a.href = `${root.dataset.board}&task=${encodeURIComponent(task)}`;
    a.textContent = tile(task).querySelector("b").textContent;
    li.append(before ? `${before} ` : "", a, after);
    return li;
  };

  let said = "";
  // strip tells at the top of the page who is at work, or what moved last.
  const strip = (feed, agents, checks, beta) => {
    const names = new Set(agents.map((x) => x.who)).size, list = work.querySelector("[data-work-list]");
    const lines = agents.map((x) => line(`${x.who} ${x.does}`, x.task, "."));
    for (const c of checks) lines.push(line(c.for === "card" ? "The checker tries the tests of" : "The checker checks", c.task, c.for === "card" && c.steps > 0 ? `, run ${c.step} of ${c.steps}.` : "."));
    let head = names ? `${names} agent${names > 1 ? "s are" : " is"} at work right now` : "The checker is at work right now";
    if (!lines.length) {
      head = "No agent is at work this minute";
      const last = Object.entries(feed.tasks || {}).filter(([, t]) => t.at && t.state !== "closed").sort(([, a], [, b]) => new Date(b.at) - new Date(a.at))[0];
      if (last) lines.push(line("Last:", last[0], ` ${STATE_NEWS[beta(last[1]) ? "beta" : last[1].state] || "moved"}, ${ago(last[1].at)}.`));
    }
    if (lines.length > LINES) {
      const more = document.createElement("li");
      more.textContent = `and ${lines.length - LINES + 1} more`;
      lines.splice(LINES - 1, Infinity, more);
    }
    // A link that is pressed or has the focus stays, unless there is something new to say.
    const text = head + lines.map((li) => li.innerHTML).join("");
    if (text === said) return;
    said = text;
    work.querySelector("[data-work-say]").textContent = head;
    list.replaceChildren(...lines);
    list.hidden = !lines.length;
  };

  const show = (feed) => {
    const tasks = feed.tasks || {}, checks = checksOf(feed), agents = atWork(feed);
    // Where finished work collects on a branch, it is built once a release
    // brings it to main.
    const onBeta = (t) => t.state === "merged" && !!feed.branch && !t.released;
    let done = 0, left = 0;
    for (const [id, t] of Object.entries(tasks)) {
      const li = tile(id);
      if (t.title) li.querySelector("b").textContent = t.title;
      const checking = checks.find((c) => c.task === id), by = agents.find((x) => x.task === id), beta = onBeta(t);
      if (t.state === "merged" && !beta) done++;
      else if (t.state !== "closed") left++;
      const state = beta ? "beta" : t.state;
      let text = STATES[state] || state;
      if (by) {
        text = by.does === DOING.attacking ? `${by.who} attacks its tests` : by.does === DOING["writing-tests"] ? `${by.who} writes its tests` : `${by.who} is on it`;
      } else if (checking && checking.for === "card") {
        text = "Its tests are being tried";
      }
      const moved = li.dataset.state && li.dataset.state !== state;
      li.dataset.state = state;
      li.classList.toggle("is-busy", !!checking || !!by || t.state === "leased" || t.state === "checking");
      li.querySelector("small").textContent = text;
      if (moved && !reduce) {
        li.classList.remove("is-moved");
        void li.offsetWidth; // restart the animation
        li.classList.add("is-moved");
      }
    }
    built.textContent = Number(built.dataset.built) + done;
    count.textContent = left;
    if (work) strip(feed, agents, checks, onBeta);
    if (counts) {
      counts.hidden = false;
      counts.textContent = `So far ${done + left} items: ${done} released and ${left} on their way.`;
    }
  };

  // The feed is open only while the map or the strip is on screen: how many can be open at
  // once is limited. A tile keeps its last known state without it.
  let source = null, timer = 0, fails = 0, seen = false;
  const inView = new Set();
  const status = (on) => {
    root.classList.toggle("is-live", on);
    if (work) work.classList.toggle("is-live", on);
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
    const want = inView.size > 0 && !document.hidden;
    if (want && !source) open();
    else if (!want) close();
  };
  const watch = new IntersectionObserver((entries) => {
    for (const e of entries) inView[e.isIntersecting ? "add" : "delete"](e.target);
    follow();
  });
  watch.observe(root);
  if (work) watch.observe(work);
  document.addEventListener("visibilitychange", follow);
}

const root = document.querySelector(".fr[data-feed]");
if (root && "IntersectionObserver" in window && "EventSource" in window) start(root);
