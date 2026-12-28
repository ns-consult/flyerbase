# Give a download its own name

A link to a file in a bucket opens the file in the browser, or saves it under the last part of its name, such as `8f3a.pdf`. An app can't say that it should be saved as `Invoice May.pdf`.

`GET /v1/buckets/uploads/objects/users/alice/8f3a.pdf?download=Invoice%20May.pdf` leads to a link that saves the file under that name. `?download` without a name takes the last part of the file's own. With `alt=url` the link comes as JSON, as today. The name is part of what is signed, so nobody can change it in the link.

Any letters work, also accents, other scripts and quotes, in every current browser. A name with a slash, a backslash or a control character, one that is `.` or `..`, and one longer than 255 bytes are refused with 400.

The rules are asked as for any download, and the link lasts as long as today. In the Go SDK, `obj.URL(ctx, flyerbase.SaveAs("Invoice May.pdf"))` does the same, and `URL(ctx)` stays as it is. Without `download` everything is as today.
