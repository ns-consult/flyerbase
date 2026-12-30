// Who uses the app. On your own computer the emulator trusts the name in the
// address (?me=you). Online, people sign in with a link that they get by email.
import { refreshToken } from "/sdk/index.js";

const $ = (id) => document.getElementById(id);
const base64url = (s) => btoa(String.fromCharCode(...new TextEncoder().encode(s))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

/** Gives { url, token, me, signOut } once somebody is signed in. */
export async function signIn() {
  const { url } = await (await fetch("/config.json")).json();
  if (url) {
    const me = new URLSearchParams(location.search).get("me") || "you";
    const token = base64url(JSON.stringify({ sub: me }));
    return { url, token: () => token, me };
  }

  const auth = `${location.origin}/auth`;
  let saved = localStorage.getItem("refresh");
  const code = new URLSearchParams(location.search).get("oobCode");
  if (code) {
    history.replaceState(null, "", location.pathname);
    saved = await openLink(auth, code) ?? saved;
  }
  if (!saved) return askForEmail(auth);
  const token = refreshToken({
    url: auth,
    refreshToken: saved,
    onRefreshToken: (t) => localStorage.setItem("refresh", t),
    onSignedOut: () => { localStorage.removeItem("refresh"); location.reload(); },
  });
  localStorage.setItem("refresh", saved);
  const claims = JSON.parse(new TextDecoder().decode(Uint8Array.from(atob((await token()).split(".")[1].replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0))));
  const signOut = () => { token.signOut(); localStorage.removeItem("refresh"); location.reload(); };
  return { url: location.origin, token, me: claims.name || claims.email?.split("@")[0] || "somebody", signOut };
}

const post = (url, body) => fetch(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });

// The link proves the address only together with it, so on another device the person types it again.
async function openLink(auth, code) {
  const email = localStorage.getItem("email") ?? prompt("Your email address, once more:");
  const res = email && await post(`${auth}/v1/accounts:signInWithEmailLink`, { email, code });
  if (res?.ok) return (await res.json()).refresh_token;
  $("error").textContent = "That link doesn't work any more. Ask for a new one.";
}

// Never resolves: the person comes back through the link in the mail.
function askForEmail(auth) {
  const form = $("signin");
  form.hidden = false;
  $("app").hidden = true;
  form.onsubmit = async (e) => {
    e.preventDefault();
    const email = form.elements.email.value.trim();
    localStorage.setItem("email", email);
    const res = await post(`${auth}/v1/accounts:sendSignInLink`, { email, returnUrl: `${location.origin}/` });
    $("error").textContent = res.status === 429 ? "Too many tries. Wait a while, then ask again." : res.ok ? "" : "That didn't work. Try again.";
    // The same words whether or not the address may use the app.
    if (res.ok) $("sent").textContent = `If ${email} may use this app, a link is on its way there. Open it on this device.`;
  };
  return new Promise(() => {});
}
