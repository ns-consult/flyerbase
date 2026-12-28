# Let push messages go on when their server is restarted

When `flyerbase-messaging` is told to stop, for example during an update, a push message that it is sending right then stands still for five minutes. Only then does another server go on with it.

After this, a server that is told to stop hands back what it hasn't finished before it ends, and another one goes on with it within a few seconds. A device that already has its receipt doesn't get the message again. The server takes no new message once it is told to stop, and still answers the requests that it has begun.

It waits for its workers for as long as it waits for its requests today, and no longer: a push service that doesn't answer can't keep it from ending. A server that is killed outright behaves as it does today.
