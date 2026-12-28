// The test workload reads and writes posts and table rows.
@id("test-posts")
permit (principal is Workload, action, resource)
when { principal.roles.contains("test") };

// A write fence, as in README.md, "Long-lived pages": here it is up for a
// caller whose token says so.
@id("test-fence")
forbid (principal is Workload, action in [Action::"create", Action::"update", Action::"delete"], resource)
when { principal.roles.contains("fenced") };
