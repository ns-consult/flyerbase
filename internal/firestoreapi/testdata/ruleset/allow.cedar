// Any signed-in user may read and write. These tests cover the wire
// protocol, not rules; the rules package tests those.
@id("signed-in")
permit (principal is User, action, resource is Doc);
