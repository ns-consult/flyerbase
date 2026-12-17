// Rule 4. Cross-document lookup.
// Firebase: allow read, update: if request.auth.uid in
//   get(/databases/$(db)/documents/projects/$(resource.data.projectId)).data.editors;
// Cedar does not fetch data. The Task carries an entity reference to its
// Project, and the PEP loads that Project into the request's entities.
@id("task-project-editors")
permit (
  principal is User,
  action in [Action::"get", Action::"update"],
  resource is Task
)
when {
  resource.project.editors.contains(principal) ||
  resource.project.owner == principal
};

// Membership through a team, the OpenFGA-shaped case: the PEP asks OpenFGA
// (or reads tuples) and adds the Team as a parent of the User.
@id("task-assignee")
permit (
  principal is User,
  action == Action::"get",
  resource is Task
)
when { resource has assignee && resource.assignee == principal };
