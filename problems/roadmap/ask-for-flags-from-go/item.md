# Ask for a flag from Go

Flyerbase serves feature flags, and the web SDK reads them. A Go program has to bring a library of its own, or write the requests itself.

`db.Flags(ctx, flyerbase.FlagContext{"plan": "pro"})` asks for all flags at once, as they are for whoever the client is signed in as, and gives a value that is read with `flags.Bool("banner", false)`, `String`, `Int`, `Float` and `JSON`. The second argument is what counts if the flag isn't there, is switched off, or is of another kind, so reading a flag never fails. `flags.Why("banner")` says which variant it is and why, or what went wrong with it.

`db.Flag(ctx, "banner", ...)` asks for one. If the flag isn't there, that is an error that is `ErrNotFound`.

If the request itself fails, both give the SDK's usual errors, and the value that comes with it still answers with the second argument each time. So a program can go on without its flags. Whole numbers keep all their digits, and a number with a fraction isn't given as an `Int`. Who somebody is comes from the token alone, whatever the context says. `flyerbase.WithConfigURL` points it at another address than the Data API's.
