# ops-actions — example action plugin

Two actions:

- **Open in Grafana** (`O`, on pods and Deployments) builds the workload
  dashboard URL (cluster, namespace, owner workload, all query-escaped) and
  asks Vigie to open it with `ui/openURL`. Vigie opens only URLs covered by
  the plugin's `network:` permission: change the base URL to something
  outside `https://grafana.example.com/d/` and the call fails with
  `PermissionDenied`.
- **Acknowledge** (`A`, on Deployments, multi-selection) writes the
  `ops.example.com/acknowledged-by` annotation (and an optional note) with
  `k8s/patch`.

What it demonstrates — **the plugin write flow**:

1. `action/preview` performs a **dry run** (`WriteOptions{DryRun: true}`):
   Vigie computes the diff itself, so the confirmation shows what will
   really change rather than a description the plugin made up.
2. Vigie asks the user to confirm (stronger confirmation on protected
   contexts, refused in read-only mode). Declined: `action/run` is never
   called.
3. `action/run` patches the confirmed targets. These writes carry the run
   token (the SDK passes it automatically) and are **covered** by the
   confirmation; any write outside the confirmed targets would be confirmed
   separately. Each write is audited with `source: plugin:ops-actions` and
   its `Reason`.

## Permissions

| Permission                                | Why                                |
|-------------------------------------------|------------------------------------|
| `k8s:read:pods`                           | pod owner, for the dashboard URL   |
| `k8s:write:deployments.apps`              | the annotation (implies read)      |
| `network:https://grafana.example.com/d/`  | open dashboards, nothing else      |
| `ui:notify`                               | success toast                      |

## Build, test, install

```sh
make test   # sdktest fake host, no cluster needed
make build  # bin/ops-actions
make dev    # vigie plugin install . --dev
```
