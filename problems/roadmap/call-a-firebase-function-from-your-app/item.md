# Call a Firebase function from your app

Firebase apps call functions with `httpsCallable`. A function made with `onCall` can run on Flyerbase only with its own checks taken out, because `firebase-functions` knows nothing of the tokens that the Auth API gives.

The program of the Firebase bridge kit that runs a Firebase function as it is, `node dist/src/run-function-main.js ./app/index.js placeOrder`, now also takes functions made with `onCall` of `firebase-functions/v2/https`. The Firebase client SDK calls them without a change.

- A call without a token reaches the function without `request.auth`.
- With a good token, `request.auth.uid` and `request.auth.token` are the caller and all their claims. The program checks the token itself: its signature, when it ends, who gave it (`FLYERBASE_ISSUER`) and for whom (`FLYERBASE_AUDIENCE`). The keys come from `FLYERBASE_JWKS_URL`, or else from `/.well-known/jwks.json` under the issuer.
- With any other token, also one without a signature, the answer is 401 with the status `UNAUTHENTICATED`, and the function isn't called. If the keys can't be had, it is 503 with `UNAVAILABLE`.
- An `HttpsError` arrives with its status, message and details. Any other error arrives as `INTERNAL` and says nothing more. It is in the log.
- A preflight request is answered as the function's `cors` says.
- `request.rawRequest` has the headers, such as the origin.

Without `FLYERBASE_ISSUER` or `FLYERBASE_AUDIENCE` the program stops at the start with a message, if the function is an `onCall` one. No answer and no line of the log has a token in it. App Check tokens aren't checked, so the function never sees one: `request.app` stays empty, and a function that insists on App Check refuses every call. The docs say so.

This is part of [#1222](https://github.com/ns-consult/flyerbase/issues/1222). It builds on `run-a-firebase-function-as-it-is`, which makes the program.
