// A recorded lead-and-verifier run, replayed in the browser for a swarm whose
// board has no tasks yet, so a visitor can see what the map does. It is
// labelled as sample data everywhere it shows, and it calls nothing: no API,
// no tokens. A real task on the board ends it.
"use strict";

const SAMPLE = {
  spec: { lead: { agent: "lead" }, verify: { agent: "verifier", per: "task" }, board: { collection: "sample" } },
  goal: { id: "run-sample", topic: "Add query listeners to the realtime API", status: "open", rounds: 1 },
  tasks: [
    ["t1", "Parse listen requests", "API", [], "Accept a query in a listen request and refuse what the API can't run."],
    ["t2", "First snapshot", "Queries", ["t1"], "Send the current matches when a listener starts."],
    ["t6", "Rules on listeners", "Security", ["t1"], "Only send documents the caller's rules let them read."],
    ["t7", "Unsubscribe cleanup", "API", ["t1"], "Free the listener's resources when it ends."],
    ["t3", "Added, changed, removed", "Queries", ["t2"], "Diff each write against the last snapshot."],
    ["t4", "Resume tokens", "Queries", ["t2"], "Let a client pick up where it left off after a reconnect."],
    ["t5", "limit() and orderBy", "Queries", ["t3"], "Keep the window right as documents move in and out of it."],
    ["t8", "Docs and an example", "Docs", ["t3", "t4"], "Document listeners and add a runnable example."],
  ],
  // [step, task, what, who or findings]. One step is 1.4 seconds.
  script: [
    [1, "*", "plan"],
    [3, "t1", "claim", "worker-1"],
    [7, "t1", "done"], [9, "t1", "verified"],
    [10, "t2", "claim", "worker-1"], [10, "t6", "claim", "worker-2"], [11, "t7", "claim", "worker-3"],
    [14, "t7", "done"], [15, "t2", "done"], [16, "t7", "verified"],
    [17, "t2", "verified"], [17, "t6", "done"],
    [18, "t3", "claim", "worker-1"], [18, "t4", "claim", "worker-3"],
    [19, "t6", "rejected", "A listener still sends documents the rules hide when a filter changes."],
    [20, "t6", "claim", "worker-2"],
    [23, "t3", "done"], [24, "t4", "done"], [25, "t3", "verified"],
    [25, "t5", "claim", "worker-1"], [26, "t4", "verified"],
    [27, "t8", "claim", "worker-3"], [28, "t6", "done"], [30, "t6", "verified"],
    [32, "t5", "done"], [33, "t8", "done"], [34, "t5", "verified"], [35, "t8", "verified"],
  ],
  step: 1400,
  hold: 8, // steps to rest on the finished run before it starts again
};

// SampleRun replays SAMPLE. board() is the board at the current step, in the
// shape /api/swarms/{name} gives it.
class SampleRun {
  constructor(onStep) {
    this.start = Date.now();
    this.onStep = onStep;
    this.timer = setInterval(() => this.onStep(), SAMPLE.step);
  }

  stop() { clearInterval(this.timer); }

  restart() { this.start = Date.now(); this.onStep(); }

  get length() { return Math.max(...SAMPLE.script.map((s) => s[0])); }

  get at() { return Math.floor((Date.now() - this.start) / SAMPLE.step) % (this.length + SAMPLE.hold); }

  board() {
    const at = this.at, base = this.start, iso = (step) => new Date(base + step * SAMPLE.step).toISOString();
    const planned = SAMPLE.script.some(([s, , w]) => w === "plan" && s <= at);
    const goal = { ...SAMPLE.goal, updated: iso(0), postedAt: iso(0), rounds: planned ? 1 : 0 };
    if (!planned) return [goal];
    const tasks = new Map(SAMPLE.tasks.map(([id, topic, area, dependsOn, objective], i) => [id, {
      id, topic, role: "build", status: "open", parent: goal.id, dependsOn, postedAt: iso(1) + String(i).padStart(2, "0"),
      updated: iso(1), author: "lead", brief: { area, objective }, attempts: 0,
    }]));
    for (const [s, id, what, x] of SAMPLE.script) {
      const t = tasks.get(id);
      if (s > at || !t) continue;
      t.updated = iso(s);
      if (what === "claim") { t.status = "claimed"; t.claim = { agent: x, expiresAt: new Date(Date.now() + 4 * 60e3).toISOString() }; t.verification = null; }
      if (what === "done") { t.status = "done"; t.result = { handin: `sample hand-in for ${t.topic}` }; }
      if (what === "verified") { t.status = "verified"; t.verification = { verdict: "passed", agent: "verifier" }; }
      if (what === "rejected") { t.status = "open"; t.attempts++; t.rejected = t.attempts; t.lastTry = "rejected"; t.claim = null; t.verification = { verdict: "rejected", agent: "verifier", findings: x }; }
    }
    return [goal, ...tasks.values()];
  }
}
