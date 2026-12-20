// The test workload reads and writes posts.
@id("test-posts")
permit (principal is Workload, action, resource is Post)
when { principal.roles.contains("test") };
