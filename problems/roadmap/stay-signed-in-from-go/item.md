# Stay signed in from a Go program

A token of the Auth API lasts fifteen minutes. The Go SDK takes a function that gives it a token before each request, but a program has to write for itself how to get the next one.

`flyerbase.RefreshToken("https://auth.example.com", refresh)` is such a function: `flyerbase.New(url, flyerbase.RefreshToken(authURL, refresh))` gives a client that stays signed in for as long as the refresh token is good. It gets a token when it first needs one, keeps it, and gets the next one a minute before that one ends, or halfway through a shorter life.

Many requests at the same moment ask the Auth API only once. If the answer has a new refresh token, that one is used from then on, and `flyerbase.OnRefreshToken(func(string))`, given as a third argument, hears of it, so that the program can save it.

If the Auth API can't be reached and the token is still good, the request goes on with it. If the refresh token is refused, the request fails with an error that is `ErrUnauthenticated`, and the refused token isn't tried again. A request that is cancelled stops waiting without disturbing the others. No error has a token in it. An empty address or an empty token is an error at the first request, before anything is sent.
