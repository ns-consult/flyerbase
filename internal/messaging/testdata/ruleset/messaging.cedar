// Anyone, guests too, may register a device and join public topics.
@id("register-devices")
permit (principal, action == Action::"registerDevice", resource);

@id("join-public-topics")
permit (principal, action == Action::"subscribe", resource)
when { resource in [Topic::"news", Topic::"offers"] };

// Services send anywhere, read receipts and manage any device.
@id("workloads")
permit (
  principal is Workload,
  action in [Action::"send", Action::"readReceipts", Action::"manageDevice"],
  resource
);

// Signed-in users may message their own devices, all or one.
@id("users-own-devices")
permit (principal is User, action == Action::"send", resource)
when {
  (resource is Recipient && resource.user == principal) ||
  (resource is Device && resource has owner && resource.owner == principal)
};
