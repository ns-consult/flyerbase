# Try your task queues on your computer

An app that puts work into a task queue can't be tried on your computer: `flyerbase-emulator` answers `POST /v1/queues/{queue}/tasks` with a 404. So a mistake with a delay or a failed task shows only on the cluster.

The emulator now takes tasks on that address as `flyerbase-data` does, with the same answers and errors. The ruleset it was started with decides, with the action `enqueue`. If that ruleset has no such action, nobody may.

- A task with `scheduleDelaySeconds` or `scheduleTime` isn't handed out before its time.
- An id that is taken adds nothing, and the answer says so.
- `flyerbase tasks` lists, shows and deletes these tasks with what the emulator prints at its start.
- `flyerbase-dispatcher`, started beside it with that NATS address and a triggers file, hands the tasks to a function on your computer. If the function fails, the task is tried again and set aside in the end, as on the cluster.
- With `-data`, tasks that still wait are there after a restart.

The docs have the whole way as commands: start the emulator, start the dispatcher with a triggers file for a local address, put a task in and see it arrive.

This is the first part of [#1237](https://github.com/ns-consult/flyerbase/issues/1237).
