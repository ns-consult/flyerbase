# Let your server write where no rule is

Firebase's server SDKs aren't held by security rules. So many apps have collections that only their server uses, such as `notifications`, and no rule for them at all. With an imported ruleset, Flyerbase refuses the server there too: "no match statement covers notifications/1".

A workload can now get, list, create, update and delete documents that no match statement covers. That goes for single requests, batches, transactions, queries on one collection, counts and sums.

Rules that were imported with `-no-workloads` leave the server out there too, as they do everywhere else. The import writes down which of the two it is, so a ruleset from before this change refuses the server as today until it is imported again. The docs say so.

For everybody else such a document stays closed, with the same answer as today: for users, also those with the role `admin`, for guests and for agents.

Where a match statement does cover a document, nothing changes.
