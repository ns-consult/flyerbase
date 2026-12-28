# Give work to a task queue from Go

`db.Enqueue(ctx, "thumbnails", flyerbase.Task{ID: "photo-42", Data: ...})` puts a task into a queue, whose function then works on it. Today a Go program has to write that request itself.

The id is optional. The answer has the task's id, when it is due, and whether a task with this id was there already, in which case nothing is added. A task can wait for a time with `At`, or for a while with `Delay`. Both together, a delay below zero, a time more than 30 days ahead and a task without data are errors before anything is sent.

`Data` can be anything that becomes JSON, and arrives as it is, with all digits of large numbers. What the rules or the API refuse arrives as the SDK's usual errors. The SDK doesn't send a task a second time by itself when an answer gets lost, and says in its docs that an id makes it safe for the program to do so.
