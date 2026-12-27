# See which rules your tests miss

`flyerbase rules test` says how many of your questions came out as expected. With `-coverage` it also says which rules no question has touched: each policy that decided none of the answers, by its name, and how many of all policies did decide one. So you see where a mistake in the rules would go unnoticed.

A policy counts as touched if it is one of those that decided an answer, whether that was a yes or a no. Questions whose answer wasn't the expected one don't count, and neither do those that can't be answered.

`-min-coverage 80` makes the command end with an error if less than 80 percent of the policies are touched, for a build. It takes 0 to 100, and anything else is refused. A failed question is still an error, whatever the coverage is.

Without the new flags, `flyerbase rules test` prints and does the same as before.
