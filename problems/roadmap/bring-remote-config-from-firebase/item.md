# Bring your Remote Config over from Firebase

`flyerbase config import template.json` reads a Remote Config template, as the Firebase CLI saves it, and prints a flag set that `flyerbase config publish` takes. Every parameter becomes a flag with the same name, type and default value, also those in parameter groups. Conditions on a random percentage of users become targeting that gives about the same share of users the value, and the same user always gets the same one. Where several conditions apply, the first one in the template's order wins, as in Firebase.

Nothing is lost without a word. For each condition that has no counterpart, the command names the condition and the parameters that use it. Those parameters go without that condition's value. The report goes to the error output, so that the flag set can still be piped into `publish`. The import itself publishes nothing.
