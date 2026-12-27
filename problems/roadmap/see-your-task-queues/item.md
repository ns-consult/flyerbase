# See what waits in your task queues

`flyerbase tasks list` shows the task queues of an environment that have tasks: for each its name, how many tasks wait, how many a function is working on or will get again, how many are planned for later and when the next of those is due, and since when the oldest one has been waiting. With `-json` it prints the same for a program to read.

`flyerbase tasks list thumbnails` shows the tasks of one queue, the oldest first: the id, when it was added, and when it is due if it is planned. It shows at most 100 unless it is told otherwise, and says if there are more. What is in a task isn't shown, since it can hold personal data. `flyerbase tasks show thumbnails photo-42` prints that one task.

A queue with tasks and no function that takes them says so. An environment without any task says that too. A queue or a task that isn't there is an error.

Looking changes nothing: no task is delivered, delayed or taken away by it.
