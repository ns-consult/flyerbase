# Preview sites that take themselves down

`flyerbase hosting deploy www ./dist -channel pr-12 -expires 7d` publishes a preview that ends by itself. The command prints when that is, and `flyerbase hosting channels www` shows it for each preview. From that moment the address answers as if the preview had been taken down, also on a server that was started later, and nobody has to run anything for it.

Each deploy to a preview sets its end anew: seven days from then with `-expires 7d`, and no end without `-expires`. The channel `live` can't be given an end: the command refuses and publishes nothing. Previews that were published before this exists have no end. Taking a preview down early works as it does today.
