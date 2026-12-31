@id("own-notes")
permit (principal is User, action, resource is Note)
when { resource.owner == principal };

@id("functions-say-what-they-saw")
permit (principal is Workload, action == Action::"create", resource is Seen)
when { resource.by == "on-note" || resource.by == "on-file" || resource.by == "send-email" || resource.by == "on-signed-up" };

@id("people-read-what-functions-saw")
permit (principal is User, action == Action::"get", resource is Seen);

@id("own-files")
permit (principal is User, action in [Action::"readObject", Action::"writeObject"], resource is StorageObject)
when { resource has owner && resource.owner == principal };

@id("workers-send-email")
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::"emails")
when { principal.roles.contains("worker") };

@id("people-say-that-they-signed-up")
permit (principal is User, action == Action::"publish", resource == EventTopic::"signed-up");
