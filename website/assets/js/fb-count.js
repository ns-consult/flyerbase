// Counts a page view, without cookies and without storing anything in the
// browser. It tells the console (docs/console.md, "Website visitors") which
// page was read, where the reader came from and how wide the screen is. The
// address is the page's path only: what follows a ? or # stays here, since
// it can hold a sign-in code.
(() => {
  const { endpoint, site } = document.currentScript.dataset;
  // Not on a local copy or a preview, and not for automated browsers.
  if (location.hostname.replace(/^www\./, "") !== site || navigator.webdriver || !navigator.sendBeacon) return;

  const count = () => {
    const view = new URLSearchParams({ p: location.pathname, t: document.title, s: screen.width });
    try {
      const from = new URL(document.referrer);
      if (from.hostname.replace(/^www\./, "") !== site) view.set("r", from.origin + from.pathname);
    } catch { /* no referrer */ }
    navigator.sendBeacon(endpoint + "?" + view);
  };

  // A tab opened in the background counts once it is looked at.
  if (document.visibilityState === "visible") return count();
  const seen = () => {
    if (document.visibilityState !== "visible") return;
    document.removeEventListener("visibilitychange", seen);
    count();
  };
  document.addEventListener("visibilitychange", seen);
})();
