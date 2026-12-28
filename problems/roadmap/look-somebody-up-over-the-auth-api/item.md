# Look somebody up over the Auth API

A server that knows somebody's id often needs their email address, or the other way around: to send an invoice, or to find who asks for help. Firebase has `getUser` and `getUserByEmail` for this. Flyerbase only has a command for a terminal.

`POST /v1/accounts:lookup` takes `{"uid": "u1"}` or `{"email": "ana@example.com"}` and gives `{"users": [...]}` with `uid`, `email`, `emailVerified`, `displayName`, `providers`, `roles`, `claims`, `disabled`, `anonymous` and `createdAt`. Capital letters in an address don't matter. An address can belong to several people, and then all of them are there, sorted by id. If nobody has it, the list is empty, and that is no error.

Up to 100 ids can be asked for at once, with `{"uids": [...]}`. Those that nobody has are simply not in the answer.

Only a workload with the role `admin` may ask, as with `accounts:setClaims`. Everybody else is refused in the same way whether the person exists or not. Somebody who was deleted or erased is never found. Nothing about how somebody signs in beyond the provider's name and their id there is given away. A request with none of the three, or with more than one, is a mistake that the answer names. Nobody is changed by it.
