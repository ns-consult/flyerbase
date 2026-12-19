// Push messages (docs/messaging.md). The Messaging API also lets a device's
// owner, or anyone holding a guest device's id, manage that device.

// Anyone, guests too, may register a device and follow published events.
@id("register-devices")
permit (principal, action == Action::"registerDevice", resource);

@id("follow-published")
permit (principal, action == Action::"subscribe", resource == Topic::"published");

// Services, such as the publisher function, send to anyone and read receipts.
@id("services-send")
permit (
  principal is Workload,
  action in [Action::"send", Action::"readReceipts", Action::"manageDevice"],
  resource
);

// Signed-in people may message their own devices, all or one.
@id("people-own-devices")
permit (principal is User, action == Action::"send", resource)
when {
  (resource is Recipient && resource.user == principal) ||
  (resource is Device && resource has owner && resource.owner == principal)
};
