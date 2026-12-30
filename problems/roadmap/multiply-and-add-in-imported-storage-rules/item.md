# Multiply and add in imported Storage rules

Most Storage rules limit an upload with `request.resource.size < 5 * 1024 * 1024`. The import of Storage rules reports "the operator * isn't translated", and refuses every such upload until somebody works the number out by hand.

It translates `*`, `+`, `-` and `%` of numbers now, a minus sign before a number, and `+` of texts, with Firebase's answers. They work wherever a value can stand: in a comparison, in a list, in a function, its arguments and `let`.

- `*` and `%` come before `+` and `-`, equal ones go from left to right, and brackets go first.
- Numbers can be whole or not: `1.5 * 1024 * 1024` is 1572864, and `-7 % 3` is -1. They can come from the rule, `resource.size`, `request.resource.size` or a claim.
- `+` of two texts joins them: `request.resource.name == 'images/' + file`, or `'u_' + request.auth.uid`. The text can come from the rule, a name in the path, the file's name or type, or a claim.
- A text with a number, a value that is missing or `null`, yes or no, a list, and a whole number that doesn't fit into 64 bits are an error. It lets nobody in, also with `!` before it, and other parts after `||` still count.

`/` stays in the report as not translated. Rulesets that were imported earlier go on as they are until they are imported again.

This is [#1446](https://github.com/ns-consult/flyerbase/issues/1446). It builds on `use-rules-for-documents-and-files-together`, which changes the same files. A test in `compare_stored_and_proposed_files_in_imported_storage_test.go` still asks that `5 * 1` is refused, and changes with this.
