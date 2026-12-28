# Import people again and keep your changes

Whoever moves from Firebase imports people more than once. Today each `flyerbase users import` puts everybody back to what the export says: somebody whom you have blocked here is let back in, and roles that you set here are gone.

With `-keep-access`, the import leaves the access of people who are here already as it is: whether they are blocked, their roles and their other claims. Names, email addresses and ways to sign in are still brought up to date, and people who are new come in as the export has them.

With and without it, the import says whose access it changes: who would be blocked or let back in, and whose roles or other claims become different, from what to what for the roles. `-dry-run` says the same and changes nothing, so one can look first. With `-json` a program can read it.

Without `-keep-access` the import changes the same as today.
