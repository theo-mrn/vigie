# company-policy — example security rules plugin

Adds two rules to Vigie's security panel, evaluated on pods and
Deployments:

| Rule                        | Severity | Flags                                                        |
|-----------------------------|----------|--------------------------------------------------------------|
| `policy.team-label`         | medium   | workloads without a non-empty `team` label (controller-owned pods are skipped: the controller is flagged instead) |
| `policy.internal-registry`  | high     | any container — init and ephemeral included — whose image is not hosted on `registry.internal` (`registry.internal:5000` counts; `registry.internal.evil.io` does not) |

What it demonstrates:

- `p.Rule`: Vigie calls `security/check` with **batches** of objects of the
  declared kinds and caches findings by `uid`+`resourceVersion`; the plugin
  returns findings only for objects of the batch;
- findings with a `Detail` and a YAML `Fix` snippet shown in the panel;
- strict matching on the registry host, as container runtimes resolve it.

## Permissions

| Permission                   | Why                                |
|------------------------------|------------------------------------|
| `k8s:read:pods`              | labels and container images        |
| `k8s:read:deployments.apps`  | labels and pod template images     |

Without read permission on a kind, Vigie sends references only and these
rules cannot judge the object (they would report missing labels): grant
both.

## Build, test, install

```sh
make test   # sdktest fake host, no cluster needed
make build  # bin/company-policy
make dev    # vigie plugin install . --dev
```
