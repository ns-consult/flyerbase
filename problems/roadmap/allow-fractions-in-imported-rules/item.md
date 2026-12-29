# Allow fractions where the rules allow a number

`request.resource.data.rating is number && request.resource.data.rating <= 5` allows 4 and 4.5 in Firestore. With imported rules, Flyerbase refuses 4.5, although the import counts the rule as translated. A rule with a fraction of its own, such as `rate >= 0.5`, isn't translated at all.

`is number` now allows whole numbers and fractions, `is int` only whole ones and `is float` only numbers that are saved as a double, as in Firestore. 5.0 saved as a double is a float.

`==`, `!=`, `<`, `<=`, `>` and `>=` between fields, claims and numbers in the rule give Firestore's answer, whether each is whole or not: 4.5 is at most 5, 5.5 isn't, and 5 equals 5.0. That goes for the new document, the stored one and one that `get()` reads, and for very large whole numbers too.

A rule that calculates with a value that can have a fraction, such as `price * 2 <= 9`, gives Firestore's answer or is reported with its line. It isn't counted as translated while it refuses what Firestore allows.

A list query whose rule compares a stored fraction gives only documents that the rule allows, or is refused.
