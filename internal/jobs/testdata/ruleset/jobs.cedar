// Services do all with any job. People with the role "analyst" start and read
// exports, and don't stop them.
@id("workloads-run-jobs")
permit (principal is Workload, action, resource is BatchJob);

@id("analysts-export")
permit (
  principal is User,
  action in [Action::"startRun", Action::"readRun"],
  resource == BatchJob::"export"
)
when { principal.roles.contains("analyst") };
