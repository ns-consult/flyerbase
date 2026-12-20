// The test workload reads and writes posts and table rows.
@id("test-posts")
permit (principal is Workload, action, resource)
when { principal.roles.contains("test") };
