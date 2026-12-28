# Sign in from Go as a service

A Go program that runs in your cluster can get a token from the Auth API with its Kubernetes service account, but it has to write the exchange itself, and again before each token runs out.

`flyerbase.New(url, flyerbase.ServiceAccount("https://auth.example.com", "/var/run/secrets/flyerbase/token"))` gives a client that does it. The second argument is the file with the service account's token. The client trades it at `POST /v1/token` when it first needs a token, keeps the answer, and gets the next one a minute before that one ends, or halfway through a shorter life. It reads the file anew each time, since Kubernetes replaces it.

Many requests at the same moment ask the Auth API only once. A request that is cancelled stops waiting without disturbing the others.

If the Auth API can't be reached or answers with a 5xx and the token is still good, the request goes on with it. If it refuses the service account, the request fails with an error that is `ErrUnauthenticated`, or `ErrPermissionDenied` when the account is known but isn't registered, and the next request tries again, since both can be put right while the program runs.

No error has a token in it. An empty address, and a file that is empty or can't be read, is an error at the first request, before anything is sent, and the error names the file. The token goes to the Auth API and nowhere else, also when that address leads to another one. Other ways to give a client its token stay as they are, and the Go SDK's page in the docs has an example.
