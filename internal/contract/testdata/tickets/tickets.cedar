// Support staff read and update tickets; the reporter reads their own.
permit (principal, action == Action::"get", resource is Ticket)
when { principal.roles.contains("support") || resource.owner == principal };
