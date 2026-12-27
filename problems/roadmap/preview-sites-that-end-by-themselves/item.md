# Preview sites that take themselves down

`flyerbase hosting deploy www ./dist -channel pr-12 -expires 7d` publishes a preview that ends by itself. The command prints when that is, and `flyerbase hosting channels www` shows it for each preview. `-expires` takes days, hours, minutes or seconds, such as `7d`, `12h` or `90s`. Anything else, zero or less included, is refused, and nothing is published.

From its end on, the address answers as if the preview had been taken down, also on a server that was started later, and `hosting channels` no longer lists it. Nobody has to run anything for it. Deploying to it again brings it back.

Each deploy to a preview sets its end anew: seven days from then with `-expires 7d`, and no end without `-expires`. That holds even if the files are the same as before. Moving a preview to another release with `hosting release` or `hosting rollback` leaves its end as it is.

The channel `live` can't be given an end: the command refuses and publishes nothing. Previews that were published before this exists have no end. Taking a preview down early works as it does today.
