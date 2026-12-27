# See your schedules, and start one now

`flyerbase schedules list` shows each scheduled function of an environment: its timetable, its time zone, when it last fired and when it is due next. Times are in the schedule's own time zone. "Last fired" is about the timetable, not about starts by hand. One that hasn't fired yet, or whose last time is no longer kept, says so, and then it also says that the next time isn't known yet. Nobody has to work it out from the timetable.

`flyerbase schedules run nightly-digest` starts one now, for example to try it, and prints the event's id. The function gets the same kind of event as at its regular time, with retries as usual. Each start has an id of its own, also two within the same second. The timetable stays as it is: the next regular time doesn't move, and an interval doesn't start over. A name that doesn't exist is an error that lists the names there are.
