// Swarm members (agents) read and write the board. Posts carry the
// author's own name.
permit (principal is Agent, action in [Action::"get", Action::"list", Action::"update"], resource is Board);
permit (principal is Agent, action == Action::"create", resource is Board);
// Hand-ins and verdicts: in these tests agents read them, and the test
// itself writes them as an agent.
permit (principal is Agent, action in [Action::"get", Action::"list", Action::"create", Action::"update"], resource is Handin);
permit (principal is Agent, action in [Action::"get", Action::"list", Action::"create"], resource is Verdict);
