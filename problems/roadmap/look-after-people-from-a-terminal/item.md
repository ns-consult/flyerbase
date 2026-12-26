# Look up a person, block them or change their roles

`flyerbase users show` finds one person by their id or their email address and prints who they are: name, email, how they sign in, roles, whether they are blocked, and since when they have been there. `flyerbase users disable` and `enable` block a person and let them back in. `flyerbase users roles` sets exactly the roles that you name, and leaves everything else about the person as it is, their other claims included.

A change works for the services that are running just as one through the Auth API does: within seconds, without a restart. If the person is as you want them already, the command says so and changes nothing. Somebody who doesn't exist is an error that says so. If two people have the same email address, the command lists their ids and changes neither.
