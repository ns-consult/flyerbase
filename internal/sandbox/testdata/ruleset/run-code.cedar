// The sample in docs/agents.md, "Running code". Agents granted the code:run
// scope may call run_code on the platform's sandbox broker, and nothing
// else on it.
@id("agents-run-code")
permit (
  principal is Agent,
  action == Action::"callTool",
  resource is Tool
)
when {
  principal.scopes.contains("code:run") &&
  resource.server == "http://flyerbase-sandbox:8080/mcp" &&
  resource.name == "run_code"
};

// The person an agent acts for must allow it too. Here: anyone with the
// analyst role. Drop this rule to keep run_code to agents in self mode.
@id("analysts-run-code")
permit (
  principal is User,
  action == Action::"callTool",
  resource is Tool
)
when {
  principal.roles.contains("analyst") &&
  resource.server == "http://flyerbase-sandbox:8080/mcp" &&
  resource.name == "run_code"
};
