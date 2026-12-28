# Take a task out of its queue

`flyerbase tasks delete thumbnails photo-42` takes one task out of a queue, whether it waits, is planned for later or was given to a function that keeps failing on it. It says that the task is gone, and the function doesn't get it again. `flyerbase tasks delete thumbnails -all` empties the queue, and says how many tasks it took out.

A task that a function is working on at this moment isn't stopped. If that attempt fails for good, the task still gets onto the list of failed events. The command names the tasks that the function had been given, since it may be working on them. A new task with the id of one that was taken out is dropped for ten minutes after the first was added, as today, and the docs say so. What comes into the queue after `-all` has begun stays in it. A task that was planned when it began goes too, also if it comes due meanwhile.

With `-json` it prints what it took out, by id. What was in the tasks is never printed. A queue or a task that isn't there is an error, and so is a command with both an id and `-all`, or with neither. Other queues and the queue's function stay as they are.
