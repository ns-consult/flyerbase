// Sign-in demo: OAuth 2.0 authorization code flow with PKCE against Keycloak,
// straight to Google (kc_idp_hint), then RFC 8693 token exchange at the
// Flyerbase Auth API. No libraries; tokens live in sessionStorage only.
(() => {
  const root = document.getElementById("fb-demo");
  if (!root) return;
  const kc = root.dataset.keycloak;
  const clientId = root.dataset.client;
  const authApi = root.dataset.auth;
  const redirectUri = window.location.origin + "/demo/";
  const $ = (id) => document.getElementById(id);
  const store = window.sessionStorage;

  const b64url = (bytes) =>
    btoa(String.fromCharCode(...new Uint8Array(bytes))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const random = (n) => b64url(crypto.getRandomValues(new Uint8Array(n)));
  const claims = (jwt) => {
    const part = jwt.split(".")[1].replace(/-/g, "+").replace(/_/g, "/");
    const json = decodeURIComponent(
      Array.from(atob(part), (c) => "%" + c.charCodeAt(0).toString(16).padStart(2, "0")).join(""),
    );
    return JSON.parse(json);
  };
  const status = (text) => { $("fb-status").textContent = text; };

  async function post(url, form) {
    const res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams(form),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(body.error_description || body.error || res.status + " " + res.statusText);
    return body;
  }

  function show() {
    const upstream = store.getItem("fb.upstream");
    const token = store.getItem("fb.token");
    $("fb-upstream-card").classList.toggle("d-none", !upstream);
    $("fb-token-card").classList.toggle("d-none", !token);
    $("fb-signout").classList.toggle("d-none", !token);
    if (upstream) $("fb-upstream").textContent = JSON.stringify(claims(upstream), null, 2);
    if (token) {
      const c = claims(token);
      $("fb-token").textContent = JSON.stringify(c, null, 2);
      status(c.anonymous ? "Signed in anonymously as " + c.sub + "." :
        "Signed in" + (upstream && claims(upstream).email ? " as " + claims(upstream).email : "") + ". Flyerbase uid " + c.sub + ".");
    }
  }

  $("fb-signin-google").addEventListener("click", async () => {
    const verifier = random(32);
    const state = random(16);
    const challenge = b64url(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)));
    store.setItem("fb.pkce", JSON.stringify({ verifier, state }));
    const url = new URL(kc + "/protocol/openid-connect/auth");
    url.search = new URLSearchParams({
      client_id: clientId, redirect_uri: redirectUri, response_type: "code",
      scope: "openid email profile", state, code_challenge: challenge,
      code_challenge_method: "S256", kc_idp_hint: "google",
    });
    window.location.assign(url);
  });

  $("fb-signin-anon").addEventListener("click", async () => {
    try {
      status("Signing in anonymously…");
      const res = await fetch(authApi + "/v1/accounts:signInAnonymously", { method: "POST" });
      const body = await res.json();
      if (!res.ok) throw new Error(body.error_description || body.error);
      store.removeItem("fb.upstream");
      store.setItem("fb.token", body.access_token);
      show();
    } catch (e) { status("Anonymous sign-in failed: " + e.message); }
  });

  $("fb-signout").addEventListener("click", () => {
    const upstream = store.getItem("fb.upstream");
    store.clear();
    if (upstream) {
      const url = new URL(kc + "/protocol/openid-connect/logout");
      url.search = new URLSearchParams({ id_token_hint: upstream, post_logout_redirect_uri: redirectUri });
      window.location.assign(url);
    } else {
      window.location.assign(redirectUri);
    }
  });

  async function finishRedirect() {
    const params = new URLSearchParams(window.location.search);
    if (!params.has("code") && !params.has("error")) return;
    window.history.replaceState(null, "", redirectUri);
    if (params.has("error")) throw new Error(params.get("error_description") || params.get("error"));
    const pkce = JSON.parse(store.getItem("fb.pkce") || "{}");
    store.removeItem("fb.pkce");
    if (!pkce.state || pkce.state !== params.get("state")) throw new Error("state mismatch, try again");
    status("Exchanging the code with Keycloak…");
    const kcTokens = await post(kc + "/protocol/openid-connect/token", {
      grant_type: "authorization_code", code: params.get("code"),
      redirect_uri: redirectUri, client_id: clientId, code_verifier: pkce.verifier,
    });
    store.setItem("fb.upstream", kcTokens.id_token);
    status("Exchanging the ID token with the Flyerbase Auth API…");
    const fb = await post(authApi + "/v1/token", {
      grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
      subject_token: kcTokens.id_token,
      subject_token_type: "urn:ietf:params:oauth:token-type:id_token",
    });
    store.setItem("fb.token", fb.access_token);
  }

  finishRedirect().then(show, (e) => { status("Sign-in failed: " + e.message); show(); });
})();
