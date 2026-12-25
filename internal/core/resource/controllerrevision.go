package resource

// ControllerRevisions is the apps/v1 ControllerRevision kind used internally
// for StatefulSet and DaemonSet rollout history and rollback. It is not part
// of Builtins() so it does not clutter the palette, and it carries
// no aliases to avoid colliding with ClusterRoles ("cr").
var ControllerRevisions = apps("controllerrevisions", "ControllerRevision")
