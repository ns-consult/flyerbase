# Ask the rules about a change to a document

`flyerbase rules ask` can be asked about a change before anybody makes it: may Bob change the title of this post, but not its owner? The question names the fields that the change touches, and the answer is the one that the Data API would get for that change. Today such a question can get a no that isn't true, because the rules don't hear which fields are meant.

It can also be asked whether somebody may make a new document, by giving the document's fields with the question. The document needn't be in the file.

The answer still begins with `yes` or `no` and names the policies that decided it. If a rule needs to know the fields and the question doesn't name them, the command says so with an error instead of answering. Questions that work today, about reading and deleting, get the same answers as before.
