# Let go of an event that a function failed on

`flyerbase functions failed` lists the events that functions didn't take. One that needs no second try stays on that list for fourteen days, together with what is in it, which can be personal data.

`flyerbase functions forget 4712-9c1e` takes one off the list, and `flyerbase functions forget -function fn-mail` takes all that this function failed on. What was in the event is deleted from the list's store, so nobody can read it there or send it again. The command says what it took off.

One that was sent again and isn't answered yet is left alone, with an error that says so. With `-function` the others still go, and it names those that it left. An id that isn't on the list is an error, and so is a function without any.

The function, its other events, and the document, schedule or queue that an event came from stay as they are.
