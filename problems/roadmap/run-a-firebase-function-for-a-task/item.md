# Run a Firebase function for a task

Firebase apps put slow work into a queue, and a function made with `onTaskDispatched` does it. Flyerbase has queues too, but such a function has to be rewritten to take their tasks.

The program of the Firebase bridge kit that runs a Firebase function as it is, `node dist/src/run-function-main.js ./app/index.js resizePhoto`, now also takes functions made with `onTaskDispatched` of `firebase-functions/v2/tasks`, with or without options.

The function gets a request for each `task.v1.dispatched` event:

- `req.data` is the task's data, any JSON, also `null`, a list, or a text in any script. A task without data has `null`.
- `req.queueName` is the queue's name in Flyerbase, `req.id` the task's id, and `req.scheduledTime` the event's time, which is when the task was added.
- `req.retryCount` is 0 the first time and one more each time after that. It comes from the dispatcher's `Flyerbase-Delivery-Attempt`, and is 0 without it.
- `req.headers` has the same things under Cloud Tasks' names, such as `x-cloudtasks-queuename`.

What the app gave to `onInit` runs once, before the first task. The answer is 2xx once the function is done, and 500 if it throws or its promise fails, also with an `HttpsError`, so that the task is tried again. An event of another kind gets a 400 that says why, and the function isn't called.

`retryConfig` and `rateLimits` in the function's options do nothing here, since the `Function` file has them. The docs show such a file with `trigger.task`, a rate and a number of tries, and how an app adds a task with `db.enqueue` in place of `getFunctions().taskQueue()`. They also say that nobody is signed in for a task, so a function must not go by `req.auth`.

This is part of [#1223](https://github.com/ns-consult/flyerbase/issues/1223).
