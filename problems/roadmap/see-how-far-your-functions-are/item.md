# See how far your functions are

When a function doesn't seem to run, it is hard to tell whether it has nothing to do, is behind, or keeps failing.

`flyerbase functions status` prints a line for each function of an environment that listens to something: its name, how many events wait for it, how many it is working on right now, how many of those were tried before, when it last finished one, and how many are on the list of failed events. A function that is behind is easy to see, as the oldest event that waits for it is shown with its age.

`flyerbase functions status fn-mail` prints one with what it listens to, its time limit, how often it is tried and how many run at once. `-json` prints either for a program to read. `-fail-over 100` ends with an error if more than 100 events wait for a function, for a check that runs by itself.

It reads over NATS, takes no event away and starts nothing. Task queues and schedules are in the list as well. A function whose events nobody hands out, because no dispatcher runs, is marked so. An environment without functions says so, and a name that isn't there is an error that says which names there are. What is in the events is never printed.
