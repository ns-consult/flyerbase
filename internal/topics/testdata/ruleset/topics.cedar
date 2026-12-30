// Any service may publish anywhere; signed-in users only to "feedback".
@id("workloads-publish")
permit (principal is Workload, action == Action::"publish", resource);

@id("users-publish-feedback")
permit (
  principal is User,
  action == Action::"publish",
  resource == EventTopic::"feedback"
)
when { principal.emailVerified };
