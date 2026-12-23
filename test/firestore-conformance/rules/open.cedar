// Open to anyone, signed in or not, as the Firestore emulator is without
// rules: the Firebase JS SDK's own tests cover the wire protocol, not rules.
// Never use this ruleset outside a test.
@id("open")
permit (principal, action, resource is Doc);
