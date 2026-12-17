// Rule 9. App-attested action.
// Firebase has no rule for this; App Check is enforced per product.
// Here the attestation token is just more context: creating an order needs
// a verified app token, whoever the user is.
@id("order-owner-create")
permit (
  principal is User,
  action in [Action::"create", Action::"get"],
  resource is Order
)
when { resource.owner == principal };

@id("order-needs-attested-app")
forbid (
  principal,
  action == Action::"create",
  resource is Order
)
unless { context has app && context.app.verified };
