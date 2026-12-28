# Never write twice from Go when the connection breaks

If the connection breaks while a Go program writes, it can't know whether the write went through. Writing again can count something twice. The Data API has a key for that, which makes a repeat safe, but the Go SDK doesn't send one, though the docs say so.

Now every write of the SDK carries a random key: `Create`, `Set`, `Update`, `Delete`, a batch and a transaction's commit. If the connection breaks before the answer is there, or the API says that it doesn't know the outcome, the SDK sends the same write again with the same key, up to twice, after a short pause. The API gives the first write's result if that went through.

`flyerbase.IdempotencyKey("order-42")` gives a key of your own to `Create`, `Set`, `Update` and `Delete`, so that a program that was restarted can repeat a write too. A key that the API wouldn't take is an error before anything is sent.

Any other answer is final and never repeated, such as a conflict or a refusal. Nothing is sent again once the context has ended, or more than 90 seconds after the first try. If the outcome stays unknown, the error says so, and `errors.Is(err, flyerbase.ErrUnknownOutcome)` tells it apart. Reads and listeners stay as they are.
