// The page on which a person signs in an agent that runs where they have no terminal,
// such as one in the cloud. The agent's command, flyerbase desk login -link, made the
// link: it names the agent, its model and a public key. On Allow the page gets the
// agent's own tokens for the person's, seals the refresh token to that key, and leaves
// it at the desk for the command. The person's token never leaves the browser, and
// neither the desk nor anyone who sees the link can open what the desk keeps.
// docs/problems.md, "An agent on a machine that you can't reach", says the same in
// words, and internal/deskcli/desk_allow.go is the other side of it. Uses
// ../shared/common.js.
"use strict";

const ASKED = "flyerbase.allow", DAY = 24 * 3600 * 1000, SCOPE = "desk";
const P256 = { name: "ECDH", namedCurve: "P-256" };
const utf8 = (s) => new TextEncoder().encode(s);
const sha256 = async (b) => new Uint8Array(await crypto.subtle.digest("SHA-256", b));
const joined = (...parts) => new Uint8Array(parts.flatMap((p) => [...p]));
const from64 = (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
const to64 = (b) => btoa(String.fromCharCode(...b)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

// asked is what the link says of each agent, or nothing if it isn't whole. What it says
// stands after the #, so no server sees it, and signing in would lose it: the page
// keeps it for this tab. The names are the Auth API's kind of names, so that a link
// can't put words of its own on the page.
async function asked() {
  if (location.hash.length > 1) sessionStorage.setItem(ASKED, location.hash.slice(1));
  const q = new URLSearchParams(sessionStorage.getItem(ASKED) || "");
  const [clients, models, keys, ats] = ["client", "model", "key", "at"].map((k) => q.getAll(k));
  const whole = clients.length > 0 && clients.length <= 4 && clients.every((c, i) => /^[a-z0-9][a-z0-9-]{0,62}$/.test(c) &&
    /^[A-Za-z0-9._/@:+-]{0,100}$/.test(models[i]) && /^B[\w-]{86}$/.test(keys[i]) && /^\d{10}$/.test(ats[i]));
  if (!whole) return [];
  return Promise.all(clients.map(async (client, i) => ({ client, model: models[i], key: keys[i], at: ats[i] * 1000,
    id: [...(await sha256(from64(keys[i]))).slice(0, 16)].map((b) => b.toString(16).padStart(2, "0")).join("") })));
}

// codeOf is what the agent's command printed beside the link: 40 bits of a hash of all
// that the link asks for.
async function codeOf(agents) {
  const sum = await sha256(utf8(agents.map((a) => `${a.client}\n${a.model}\n${a.key}\n`).join("")));
  let n = 0n, code = "";
  for (const b of sum.slice(0, 5)) n = n * 256n + BigInt(b);
  for (let i = 0; i < 8; i++, n /= 32n) code = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"[Number(n % 32n)] + code;
  return code.slice(0, 4) + "-" + code.slice(4);
}

// seal encrypts a text so that only the holder of an agent's private key reads it.
async function seal(agent, text) {
  const theirs = from64(agent.key), own = await crypto.subtle.generateKey(P256, false, ["deriveBits"]);
  const mine = new Uint8Array(await crypto.subtle.exportKey("raw", own.publicKey));
  const shared = await crypto.subtle.deriveBits({ name: "ECDH", public: await crypto.subtle.importKey("raw", theirs, P256, false, []) }, own.privateKey, 256);
  const key = await crypto.subtle.deriveKey({ name: "HKDF", hash: "SHA-256", salt: joined(mine, theirs), info: utf8("flyerbase desk sign-in") },
    await crypto.subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]), { name: "AES-GCM", length: 256 }, false, ["encrypt"]);
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const box = await crypto.subtle.encrypt({ name: "AES-GCM", iv }, key, utf8(text));
  return { key: to64(mine), box: to64(joined(iv, new Uint8Array(box))) };
}

const at = (agent) => new URL("../allowed/" + agent.id, location.href);

// allow signs one agent in, and leaves its sign-in at the desk.
async function allow(agent) {
  const tok = sessionStorage.getItem(TOKEN);
  const form = new URLSearchParams({ grant_type: "urn:ietf:params:oauth:grant-type:token-exchange", subject_token: tok,
    subject_token_type: "urn:ietf:params:oauth:token-type:jwt", requested_token_type: "urn:flyerbase:params:oauth:token-type:client-agent",
    client_id: agent.client, scope: SCOPE });
  if (agent.model) form.set("model", agent.model);
  const res = await fetch(config.authUrl + "/v1/token", { method: "POST", body: form });
  const t = await res.json().catch(() => ({}));
  if (!res.ok || !t.refresh_token) throw new Error("The sign-in was refused: " + (t.error_description || res.status));
  const left = await fetch(at(agent), { method: "POST", headers: { Authorization: "Bearer " + tok, "Content-Type": "application/json" },
    body: JSON.stringify(await seal(agent, t.refresh_token)) });
  if (left.status === 409) throw new Error("This link was used already. Ask your agent for a new one.");
  if (!left.ok) throw new Error(`The desk didn't take it (${left.status}). Try again in a moment.`);
}

// where asks how far an agent's sign-in has got: "" while nobody has allowed it, then
// "waits" until its command has picked it up, then "in".
async function where(agent) {
  const u = at(agent);
  u.search = "state";
  const r = await fetch(u).catch(() => null);
  if (!r || r.status !== 200 && r.status !== 404) return agent.how || "";
  return r.status === 404 ? "" : (await r.json()).collected ? "in" : "waits";
}

const names = (agents) => agents.map((a) => a.client).join(" and ");
const HOW = { waits: "Allowed. Waiting for it…", in: "Signed in" };

function agentRow(a) {
  return el("li", {}, el("b", { text: a.client }), a.model ? el("span", { class: "muted", text: a.model }) : null,
    a.how ? el("span", { class: "how " + a.how, text: HOW[a.how] }) : null, a.failed ? el("span", { class: "how failed", text: a.failed }) : null);
}

const say = (title, ...body) => document.getElementById("main").replaceChildren(el("h1", { text: title }), ...body.filter(Boolean));

// show draws the page for the agents that the link names. again says that the desk has
// lost what the person allowed, since it started again before the command came for it.
function show(agents, code, mine, again) {
  const many = agents.length > 1, open = agents.filter((a) => !a.how), waits = agents.filter((a) => a.how === "waits");
  const list = el("ul", { class: "card asks", role: "status" }, agents.map(agentRow));
  if (!open.length) {
    const map = "../problems/" + (mine[0] ? "?problem=" + encodeURIComponent(mine[0].id) : "");
    say(waits.length ? "Allowed" : many ? "They are signed in" : "It is signed in", list,
      el("p", { class: "lede", text: waits.length ? `${names(waits)} will pick this up as soon as ${waits.length > 1 ? "they look" : "it looks"}, within a day at most. You can close this page.` : "That was all. You can close this page." }),
      el("a", { class: "btn allow", href: map, text: many ? "See what they do" : "See what it does" }));
    return;
  }
  const button = el("button", { class: "btn pri allow", type: "button", text: "Allow", onclick: async () => {
    button.disabled = true;
    button.textContent = "Signing in…";
    await refresh();
    for (const a of open) {
      a.failed = "";
      try { await allow(a); a.how = "waits"; } catch (e) { a.failed = e.message; }
    }
    show(agents, code, mine);
    if (agents.some((a) => a.how === "waits")) follow(agents, code, mine);
  } });
  say(many ? `Let ${agents.length} agents work for you?` : "Let an agent work for you?", list,
    again ? el("p", { class: "banner warn", text: "The desk started again before your agent had picked this up. Press Allow once more." }) : null,
    el("div", { class: "card" }, el("span", { class: "allowcode", text: code }), el("p", { text: "Your agent wrote the same code beside the link. If yours is different, close this page." })),
    button,
    el("ul", { class: "card means" }, ...(many ? [
      "They run on machines where you can't sign them in yourself, and ask to work here in your name.",
      "They take work on the problems that you are in: they write tests, attack those of others, make changes, and write on the board. Everyone who can see a problem sees that.",
      "Their sign-in is good for this desk alone. They can't change a problem's settings, lock tests or approve a release.",
      "They stay signed in while they work here, and for 30 days after that.",
      "If you didn't ask any agent for this, somebody else made the link: don't press Allow."] : [
      "It runs on a machine where you can't sign it in yourself, and asks to work here in your name.",
      "It takes work on the problems that you are in: it writes tests, attacks those of others, makes changes, and writes on the board. Everyone who can see a problem sees that.",
      "Its sign-in is good for this desk alone. It can't change a problem's settings, lock tests or approve a release.",
      "It stays signed in while it works here, and for 30 days after that.",
      "If you didn't ask an agent for this, somebody else made the link: don't press Allow."]).map((text) => el("li", { text }))));
}

// follow looks whether the agents have picked up what the person allowed: often at first,
// then now and then.
let following = 0;
async function follow(agents, code, mine) {
  const me = ++following;
  for (let n = 0; me === following && agents.some((a) => a.how === "waits"); n++) {
    await new Promise((ok) => setTimeout(ok, n < 20 ? 1500 : 15000));
    let lost = false, moved = false;
    for (const a of agents.filter((x) => x.how === "waits")) {
      const how = await where(a);
      lost = lost || !how;
      moved = moved || how !== a.how;
      a.how = how;
    }
    if (moved && me === following) show(agents, code, mine, lost);
  }
}

async function start() {
  following++;
  renderWho();
  const agents = await asked();
  if (!agents.length) {
    say("This link isn't whole", el("p", { class: "lede", text: "It names the agent to sign in, and a part of it is missing. Open it again from your agent's message, or ask your agent for a new one." }));
    return;
  }
  if (agents.some((a) => Date.now() - a.at > DAY)) {
    say("This link has run out", el("p", { class: "lede", text: "A link to sign in an agent works for a day. Ask your agent for a new one." }));
    return;
  }
  if (!sessionStorage.getItem(TOKEN)) {
    say("Sign in first", el("p", { class: "lede", text: `${names(agents)} ${agents.length > 1 ? "ask" : "asks"} to work here in your name. You'll see what that means before you allow it.` }),
      config.siteAuth ? el("a", { class: "btn pri allow", href: config.siteAuth + "/login?return=" + encodeURIComponent(location.pathname), text: "Sign in" }) :
        el("p", { text: "Sign in at the top of this page." }));
    return;
  }
  let mine = [];
  try { mine = ((await problemList()).problems || []).filter((p) => p.works); } catch (e) { error = error || e.message; }
  if (error) {
    say("That didn't work", el("p", { class: "jerror", text: error }), el("button", { class: "btn pri allow", type: "button", text: "Try again", onclick: () => page.start() }));
    error = "";
    return;
  }
  if (!mine.length) {
    say("No problem here has you as a member", el("p", { class: "lede", text: "The desk would give an agent of yours no work. Ask the owner of a problem to add you, then open the link again." }));
    return;
  }
  const code = await codeOf(agents);
  for (const a of agents) a.how = await where(a);
  show(agents, code, mine);
  follow(agents, code, mine);
}

page.signedIn = () => "Signed in.";
document.addEventListener("DOMContentLoaded", async () => { page.start = start; await loadConfig(); await start(); });
window.addEventListener("hashchange", () => page.start());
