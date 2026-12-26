# See what a function failed on, and send it again

`flyerbase functions failed` lists the events that Flyerbase gave up delivering to your functions: the function, when it happened, why, after how many attempts, and an id for each failure. It can show one function's only. The event's content is printed only if you ask for that one event, since it can hold personal data.

`flyerbase functions resend` sends one of them again, or all of one function's, once you have fixed it. Only the function that failed gets the event, not others that listen to the same change. It arrives as the same event with the same id, so that a function which remembers ids still sees that it is the same. An event that succeeds this time leaves the list. One that fails again is listed once, with the new reason. Nothing is ever sent again by itself.
