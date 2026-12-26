# See your schedules, and start one now

`flyerbase schedules list` shows each scheduled function of an environment: its timetable, its time zone, when it last fired and when it is due next. One that hasn't fired yet, or whose last time is no longer kept, says so.

`flyerbase schedules run nightly-digest` starts one now, for example to try it. The function gets the same kind of event as at its regular time, with an id of its own, and with retries as usual. The timetable stays as it is: the next regular time doesn't move, and an interval doesn't start over. A name that doesn't exist is an error that lists the names there are.
