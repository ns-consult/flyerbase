# See what a rollback of your site would change

`flyerbase hosting diff shop live` shows what a rollback of that channel would change before you do it: it compares the release that `live` serves now with its previous one, the one that `flyerbase hosting rollback shop live` would go back to. `flyerbase hosting diff shop live 3f9c2a1b7d04e5f6` compares with that release instead.

It shows the same as a deploy with `-dry-run`: the files that would be new, changed or gone, the kinds of rules that differ, and how many files stay the same. With `-json` it prints that for a program to read. If nothing would change, it says so, and the command succeeds either way.

A site, channel or release that isn't there is an error that says which, and so is a channel without a previous release. Nothing is moved, uploaded or stored by it.
