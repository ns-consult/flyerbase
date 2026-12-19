// Any service may enqueue anywhere; signed-in users only to "emails".
@id("workloads-enqueue")
permit (principal is Workload, action == Action::"enqueue", resource);

@id("users-enqueue-emails")
permit (
  principal is User,
  action == Action::"enqueue",
  resource == TaskQueue::"emails"
)
when { principal.emailVerified };
