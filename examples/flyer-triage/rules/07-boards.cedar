// The weekend-guide swarm's board (agents/guide/swarm.yaml). Its members
// read and write goals and tasks there; the board tools decide who may
// claim, complete and verify what. Nobody else reads or writes it through
// the Data API: the console reads the board from the commit log, and the
// run controller posts goals as the operator.
@id("agent-board")
permit (
  principal is Agent,
  action in [Action::"get", Action::"list", Action::"create", Action::"update"],
  resource is Board
)
when { principal.scopes.contains("boards:write") };
