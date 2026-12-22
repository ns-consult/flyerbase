// Swarm members (agents) read and write the board. Posts carry the
// author's own name.
permit (principal is Agent, action in [Action::"get", Action::"list", Action::"update"], resource is Board);
permit (principal is Agent, action == Action::"create", resource is Board);
