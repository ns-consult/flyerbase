// Any signed-in user may read and write. The spike tests the wire protocol,
// not rules; Flyerbase's rules tests cover those.
@id("signed-in")
permit (principal is User, action, resource is Doc);
