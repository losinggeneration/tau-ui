"use strict";

// Chrome on Android only shows notifications through a service worker, so this
// one exists to open the instance a notification names. It caches nothing.
self.addEventListener("notificationclick", event => {
  const path = event.notification.data;
  event.notification.close();
  event.waitUntil(clients.matchAll({ type: "window", includeUncontrolled: true }).then(pages => {
    const open = pages.find(page => new URL(page.url).pathname === path);
    return open ? open.focus() : clients.openWindow(path);
  }));
});
