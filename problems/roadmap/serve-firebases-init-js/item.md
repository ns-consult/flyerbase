# Serve the Firebase settings a site asks for

A site on Firebase Hosting can load its Firebase settings from `/__/firebase/init.js` and `/__/firebase/init.json`. On Flyerbase both are a 404, and a site that needs them doesn't start.

A `firebase.json` given with `-config`, or a site config, can now have `"firebaseConfig": {"projectId": "…", "apiKey": "…"}` for its site. `/__/firebase/init.json` answers with that object, and `/__/firebase/init.js` with a script that calls `firebase.initializeApp` with it. Both have the right content type and aren't kept by a cache without asking again.

The values are those of the release that the channel shows, so a rollback brings the old ones back. `hosting deploy -dry-run` says when they differ. `hosting serve` answers in the same way.

`firebaseConfig` holds only text values, and a deploy stops at anything else and names the key. These settings are open to everybody who visits the site, and the docs say so.

A file of the site at one of these two addresses wins. Without `firebaseConfig` both stay a 404, as today, and so does everything else under `/__/`.
