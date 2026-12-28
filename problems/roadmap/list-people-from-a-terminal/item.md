# See who your people are

`flyerbase users list` prints the people of an environment, one per line: the id, the email address, the roles, and whether they are blocked. Today one has to know somebody's id or address to find them.

`-role admin` shows only those who have that role, and `-blocked` only those who are blocked. Both together show who is both. It shows at most 100 people unless `-limit` says otherwise, always in the order of their ids, and says if there are more. `-after ID` goes on behind that person. With `-count` it prints only how many there are.

With `-json` it prints one object per person and line for a program, with `id`, `email`, `roles` and `blocked`. Other claims are never shown, since they can hold anything.

People who were deleted or erased aren't listed. Nobody is changed, and names or roles can't change what the terminal shows. An environment without people says so.
