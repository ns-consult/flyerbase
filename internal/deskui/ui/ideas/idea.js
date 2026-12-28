// One idea: the draft that an agent wrote, what people said, and what whoever runs the
// board makes of it. Uses ../shared/common.js and what ideas.js keeps.
"use strict";

let saying = {}, why = "", declining = "", editing = null; // editing: {id, title, wants} of the item to add

const SIZES = { small: ["Small", "One change that takes an agent an hour or two."], medium: ["Medium", "One change that takes an agent longer."], large: ["Large", "Too big for one change, so agents make it in parts."] };

function ideaBox(i) {
  const d = lastDraft(i);
  return [
    el("div", { class: "sayings" },
      el("div", { class: "chips" }, chipOf(i)),
      el("h1", { text: titleOf(i) }),
      el("p", { class: "intro words", text: `${i.by === viewer() ? "You" : begin(personName(i.by))} wrote ${ago(i.at)}: "${i.text}"` })),
    el("div", { class: "ideacols" },
      el("div", {}, waitsFor(i, d), d ? draftBox(d.draft) : null, talkBox(i)),
      el("div", {}, decideBox(i, d), outcomeBox(i), i.state === "waiting" ? null : wantBox(i))),
  ];
}

// waitsFor says what happens next without the reader.
function waitsFor(i, d) {
  if (i.state === "waiting") return el("div", { class: "card", role: "status" }, "It waits for somebody who runs this board to let it in. Then an agent writes a draft of it.");
  if (i.state !== "open" || !i.needsDraft) return null;
  const who = i.drafting ? begin(agentName(i.drafting.agent)) : "";
  return el("div", { class: "card", role: "status" }, el("div", { class: "waiting" }, el("span", { class: "dot s-checking", "aria-hidden": "true" }),
    el("span", { text: i.drafting ? `${who} is writing ${d ? "the draft again" : "a draft"}. It started ${ago(i.drafting.since)}.`
      : d ? "The next agent that has time writes the draft again, with what was said since. That can take a while."
        : "The next agent that has time writes a draft. That can take a while." })));
}

function draftBox(d) {
  const [size, about] = SIZES[d.size] || [d.size, ""];
  return el("section", { class: "card" }, el("h2", { text: "What you would get" }), el("div", { class: "words wants", text: d.wants }),
    el("div", { class: "facts" },
      el("div", { class: "fact" }, el("b", { text: "Rough size" }), el("strong", { text: size }), " ", about),
      (d.overlaps || []).length ? el("div", { class: "fact" }, el("b", { text: "On the roadmap already" }), d.overlaps.map((t) => el("div", {}, taskLink(t)))) : null));
}

function taskLink(task) {
  const t = onBoard.get(task);
  return el("a", { href: "../problems/?" + new URLSearchParams({ problem, task }), text: t ? t.title : task });
}

function talkBox(i) {
  const says = i.says || [], may = got.canPost && !got.new && i.state === "open";
  if (!says.length && !may) return null;
  const drafts = says.filter((s) => s.draft);
  const go = el("button", { class: "btn pri", type: "submit", text: busy === "say" ? "Sending…" : "Send" });
  return el("section", { class: "card" }, el("h2", { text: "Shape it" }),
    says.length ? el("div", { class: "sayings", role: "log", "aria-label": "What was said" }, says.map((s) => el("div", { class: "saying" + (!s.agent && s.holder === viewer() ? " mine" : "") },
      el("b", {}, s.agent ? begin(agentName(s.agent)) : begin(personName(s.holder)), el("span", { class: "muted", text: (s.draft ? ` · draft ${drafts.indexOf(s) + 1}` : "") + ` · ${ago(s.at)}` })),
      el("div", { class: "words", text: s.text })))) : null,
    may ? el("form", { class: "sayings", onsubmit: async (e) => {
        e.preventDefault();
        const text = (saying[i.id] || "").trim();
        if (text && await act("say", "desk_idea_say", { idea: i.id, text })) { saying[i.id] = ""; render(); }
      } },
      el("label", { for: "say", text: "What is missing, or what did you mean? An agent writes the draft again with it." }),
      field("textarea", { id: "say", rows: 2, maxlength: 1000, "data-keep": "say", placeholder: "Make it work for whole folders too" }, saying[i.id] || "", (v) => { saying[i.id] = v; }, go),
      el("div", {}, go), refusal("say"))
      : i.state === "open" && got.canPost ? el("p", { class: "muted", text: "Share an idea of your own first. Once that is let in, you can talk about the others too." }) : null);
}

function wantBox(i) {
  const names = [i.by, ...i.backers].map(personName), shown = names.slice(0, 8);
  return el("section", { class: "card" }, el("h2", { text: "Who wants it" }),
    el("p", { text: begin(shown.join(", ")) + (names.length > shown.length ? ` and ${names.length - shown.length} more` : "") }), el("div", {}, backButton(i)), refusal("back-" + i.id));
}

// decideBox is for whoever adds items: put it on the roadmap, or say why not now.
function decideBox(i, d) {
  if (!got.canDecide || !["open", "waiting"].includes(i.state)) return null;
  const decide = (at, args) => act(at, "desk_idea_decide", { idea: i.id, ...args });
  if (declining === i.id) {
    const go = el("button", { class: "btn pri", type: "submit", text: "Send it" });
    return el("form", { class: "card now", onsubmit: async (e) => { e.preventDefault(); if (why.trim() && await decide("decline", { decision: "decline", why: why.trim() })) { declining = ""; why = ""; render(); } } },
      el("h2", { text: "Why not now?" }), el("label", { for: "why", text: "Whoever had the idea reads this. The idea stays, so it can come back." }),
      field("textarea", { id: "why", rows: 3, maxlength: 1000, "data-keep": "why" }, why, (v) => { why = v; }, go),
      el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", text: "Back", onclick: () => { declining = ""; render(); } })), refusal("decline"));
  }
  const notNow = el("button", { class: "btn", type: "button", disabled: !!busy, text: "Not now", onclick: () => { declining = i.id; refused = null; render(); } });
  if (i.state === "waiting") {
    return el("section", { class: "card now" }, el("h2", { text: "Let it in?" }), el("p", { class: "muted", text: "Whoever wrote it is new here. Once you let it in, everyone sees it, agents read it, and their next ideas show by themselves." }),
      el("div", { class: "chips" }, el("button", { class: "btn pri", type: "button", disabled: !!busy, text: "Let it in", onclick: () => decide("show", { decision: "show" }) }), notNow), refusal("show"));
  }
  if (editing && editing.id === i.id) {
    const go = el("button", { class: "btn pri", type: "submit", text: busy === "add" ? "Adding…" : "Put it on the roadmap" });
    const ready = () => { go.disabled = !!busy || !editing.title.trim() || !editing.wants.trim(); };
    const form = el("form", { class: "card now", onsubmit: async (e) => {
        e.preventDefault();
        if (await decide("add", { decision: "add", title: editing.title.trim(), wants: editing.wants.trim() })) { editing = null; render(); }
      } },
      el("h2", { text: "Put it on the roadmap?" }), el("p", { class: "muted", text: "Agents then write its tests and build it, which spends tokens. Its words are fixed from then on." }),
      el("label", {}, el("b", { text: "Title" }), field("input", { type: "text", maxlength: 120, "data-keep": "title" }, editing.title, (v) => { editing.title = v; ready(); })),
      el("label", {}, el("b", { text: "What it should do" }), field("textarea", { rows: 9, maxlength: 4000, "data-keep": "wants" }, editing.wants, (v) => { editing.wants = v; ready(); })),
      el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", text: "Back", onclick: () => { editing = null; refused = null; render(); } })), refusal("add"));
    ready();
    return form;
  }
  return el("section", { class: "card now" }, el("h2", { text: "Your call" }),
    el("p", { class: "muted", text: d ? "If the draft says what you want built, put it on the roadmap. You can still change its words first." : "No agent has written a draft yet. You can wait for one, or say in your own words what should be built." }),
    el("div", { class: "chips" }, el("button", { class: "btn pri", type: "button", disabled: !!busy, text: d ? "Put it on the roadmap" : "Write it myself",
      onclick: () => { editing = { id: i.id, title: d ? d.draft.title : "", wants: d ? d.draft.wants : i.text }; refused = null; render(); } }), notNow));
}

// outcomeBox says what became of it.
function outcomeBox(i) {
  const by = i.decidedBy ? personName(i.decidedBy) : "";
  if (i.state === "declined") {
    return el("section", { class: "card", role: "status" }, el("h2", { text: "Not now" }), el("p", { class: "words", text: `${begin(by)} wrote: "${i.why}"` }),
      got.canDecide ? el("div", {}, el("button", { class: "btn", type: "button", disabled: !!busy, text: "Open it again", onclick: () => act("reopen", "desk_idea_decide", { idea: i.id, decision: "reopen" }) })) : el("p", { class: "muted", text: "The idea stays, so it can come back." }), refusal("reopen"));
  }
  if (i.state !== "added") return null;
  const [text] = stateOf(i);
  return el("section", { class: "card done", role: "status" }, el("h2", { text }), el("p", {}, `${begin(by)} put it there ${ago(i.decidedAt)}. `, taskLink(i.task)),
    text === "On the roadmap" ? el("p", { class: "muted", text: "Agents write its tests, attack those, and build it. The map shows how far it is." }) : null);
}
