# Use every command with the emulator

Commands such as `flyerbase data history` read the log themselves. With the local emulator that is hard: its log has another address at each start, and nothing says which.

`flyerbase-emulator -nats 127.0.0.1:4222` gives the log that address. Without the flag it takes a free one, as today. Either way the emulator prints, when it is ready, what the commands need: a line ready to copy, `export FLYERBASE_NATS_URL=nats://127.0.0.1:4222`, and one with the project and environment to give them.

If the address is taken, the emulator says so and ends, and leaves nothing behind. An address that other computers can reach is refused, since nothing in the emulator asks who somebody is. The rest of what it does stays the same.
