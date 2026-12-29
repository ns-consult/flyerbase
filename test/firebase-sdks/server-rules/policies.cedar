// The Admin SDK is the app's server: a workload, not a user with a role.
@id("server")
permit (principal is Workload, action, resource is Doc);

// Any signed-in user, for the client SDKs. Somebody without a token gets
// nothing, which shows that the suites' tokens are what lets them in.
@id("signed-in")
permit (principal is User, action, resource is Doc);
