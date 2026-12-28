# See your devices and their topics

An app can register a device for push messages and put it in topics, but it can't ask afterwards what is there. So a settings page can't show which messages somebody gets, or on which devices.

`GET /v1/messaging/devices` gives the devices of whoever asks: for each its `id`, its `provider` and its `topics`, sorted. `GET /v1/messaging/devices/{id}` gives one of them. A device's push token is never in an answer, since whoever has it can send to that device.

Somebody's own devices need no rule, as with taking one off. `?uid=bob` asks for another person's, and that needs the action `manageDevice` on each of them: those that the rules refuse are left out. One device that belongs to somebody else is refused without that action, and a device without an owner is given to whoever knows its id, as today.

Somebody without devices gets an empty list. Somebody who isn't signed in and asks for the list gets 401. A device that was taken off is in no list, and asking for it is 404. Nothing is changed by asking.
