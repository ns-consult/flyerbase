// Shows the alerts that the desk sends to this browser, and opens their page on a tap
// (docs/problems.md, "Alerts"). It keeps no pages: the board is only worth something live.
"use strict";

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (e) => e.waitUntil(self.clients.claim()));

self.addEventListener("push", (e) => {
  let n = {};
  try { n = e.data.json().notification || {}; } catch { /* a browser wants something shown for each push */ }
  e.waitUntil(self.registration.showNotification(n.title || "Something on the board needs you", { body: n.body || "", icon: "icon-192.png", tag: n.link || "", data: { link: n.link || "" } }));
});

self.addEventListener("notificationclick", (e) => {
  e.notification.close();
  const here = new URL("./", self.location), to = new URL(e.notification.data.link || "./", here);
  e.waitUntil(self.clients.openWindow(to.origin === here.origin ? to.href : here.href));
});
