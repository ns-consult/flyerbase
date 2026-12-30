# Let people in from a Firebase tenant

An app that keeps Firebase Authentication can send its ID tokens to Flyerbase as they are (`-firebase-project`). If its people sign in to a tenant of Google's Identity Platform, every one of them is refused: "multi-tenant Firebase tokens are not supported".

The services that take Firebase's tokens (data, realtime, storage, messaging, config) get `-firebase-tenants shop-a1b2c,depot-d3e4f`, the tenants of that project whose people may come in. A token's tenant is the one that Google signed, `firebase.tenant`, and nothing else in the token or the request can name another. It is looked at only once the signature, project, issuer and times are right.

- Somebody from a tenant that isn't in the list is refused, and so is everybody from a tenant if the flag isn't there, as today. People who sign in to the project itself still come in, unless `-require-firebase-tenant` is given.
- Two tenants can each have somebody with the same uid, and so can the project itself. To Flyerbase they are different people: somebody from a tenant is `shop-a1b2c.UID`, in events, roles and whether they are disabled. Links that the Auth API keeps for the project's own people never count for them. Somebody of the project whose own id would read like that of a listed tenant's people is refused.
- Rules see what Firestore's see: `request.auth.uid` is the uid as Firebase has it, and `request.auth.token.firebase.tenant` is the tenant.
- An empty name in the list, one that is there twice, one with other characters than letters, digits and hyphens, and either flag without what it needs (`-firebase-project`, or a list) stop the service at the start with an error that names the flag.

Flyerbase's own tokens, and Firebase's where neither flag is set, are treated as before. The guide says how to set it up, and that rules have to check the tenant themselves, as with Firestore.

This is part of [#1331](https://github.com/ns-consult/flyerbase/issues/1331).
