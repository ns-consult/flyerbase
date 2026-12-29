# Stay signed in from the browser

A token of the Auth API lasts fifteen minutes. The web SDK takes a function that gives it a token, but every app has to write for itself how to get the next one, keep it over a reload, and tell its other tabs.

`refreshToken({ url: "https://auth.example.com", refreshToken })` in `@flyerbase/web` now makes such a function. With `const session = refreshToken({ … })`, `new Flyerbase({ url, token: session })` stays signed in for as long as the refresh token is good. It gets a token when it first needs one, and the next one a minute before that one ends, or halfway through a shorter life.

- Many requests at the same moment ask the Auth API only once.
- If the answer has a new refresh token, that one is used from then on, and the option `onRefreshToken(token)` hears of it, so that the app can save it.
- `await session.refresh()` gets a new token right away, for example after somebody's claims changed. Requests that start after it use the new one.
- If the Auth API can't be reached and the token is still good, requests go on with it.
- If the Auth API refuses the refresh token, the request fails with a `FlyerbaseError` whose status is 401, the option `onSignedOut()` is called once, and the refused token isn't sent again.
- `session.signOut()` forgets both tokens. Requests after it fail in the same way, also if an answer from the Auth API was still on its way.

A `fetch` of the app's own can be given as an option, as for the client. No error has a token in it. An empty address or an empty token throws at once.

The README shows how an app keeps the refresh token and tells its other tabs, and says what it means to keep one in the browser. Signing in with a redirect isn't part of this.

This is the first part of [#1217](https://github.com/ns-consult/flyerbase/issues/1217).
