// The Admin SDK is the app's server: a workload, not a user with a role.
@id("server")
permit (principal is Workload, action, resource is Doc);
