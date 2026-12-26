# See what a function failed on, and send it again

`flyerbase functions failed` lists the events that Flyerbase gave up delivering to your functions, failed tasks from task queues included: the function, when it gave up, why, the status that the function answered, after how many attempts, and an id for each failure. It can show one function's only. It goes back 14 days, as long as failed events are kept. The event's content is printed only if you ask for that one failure, since it can hold personal data.

`flyerbase functions resend` sends one of them again, or all of one function's, once you have fixed it. Only the function that failed gets the event, not others that listen to the same change. It arrives as the same event with the same id, so that a function which remembers ids still sees that it is the same.

A failure leaves the list once the function has accepted the event. Until then it stays there and is shown as sent again, and sending it once more is refused. If it fails again, it is listed once, with the new reason, and can be sent again. Nothing is ever sent again by itself.

Two kinds can't be sent again, and `resend` says so and why: an event that couldn't be read, and one whose chain of events was too long. A failure whose function no longer exists is an error too. When all of a function's are sent, those that can't be are named and the others still go.
