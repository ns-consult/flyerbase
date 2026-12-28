# Sign somebody out everywhere

Somebody who loses a phone wants to be signed out on it. Today the only way is to block them, which also keeps them out everywhere else. Firebase has `revokeRefreshTokens` for this.

`POST /v1/accounts:signOut` signs out whoever sends it, on all devices: every refresh token that they got before is refused from then on, and so are those of agents that they connected. With `{"uid": "u1"}` a workload with the role `admin` does it for somebody else, as with `accounts:setDisabled`. Anybody else who names another person is refused.

They can sign in again at once, and what they get then works. Nothing else about them changes: their id, roles, claims, and whether they are blocked. A token that is out already works until it ends, at most fifteen minutes later, and the docs say so.

The answer has the time from which on sign-ins count. Doing it again later signs out what came in between. It is one event `auth.v1.userUpdated`, so it outlasts a restart and holds on every server. An id that nobody has is 404. A person who was never signed out keeps the refresh tokens they have.
