# Look up a person, block them or change their roles

`flyerbase users show` prints who somebody is: id, name, email, how they sign in, roles, whether they are blocked, and since when they have been there. How they sign in is Google or Apple by name, and the provider's address for any other. `flyerbase users disable` and `enable` block a person and let them back in. `flyerbase users roles` sets exactly the roles that you name, and leaves everything else about the person as it is, their other claims included.

All four take the person's id or their email address, in which capital letters don't matter. If several people have the address, the command lists their ids and changes nobody. Somebody who doesn't exist is an error that says so.

Taking all roles away needs `-none`. `flyerbase users roles` with no role and without `-none` is refused, since it could be a slip.

A change works for the services that are running just as one through the Auth API does: within seconds, without a restart. As with that one, a sign-in hook that sets roles can set them anew at the next sign-in. If the person is as you want them already, the command says so and changes nothing. The order of roles, or one named twice, makes no difference.
