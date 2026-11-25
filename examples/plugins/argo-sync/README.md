# argo-sync — example column plugin

Adds a **SYNC** column to the list of Argo CD applications
(`applications.argoproj.io`):

| Application state            | Cell                        | Health |
|------------------------------|-----------------------------|--------|
| Synced, Healthy              | `Synced (3m)`               | ok     |
| OutOfSync, Progressing       | `OutOfSync/Progressing`     | warn   |
| any, Degraded or Missing     | `Synced/Degraded`           | bad    |
| no status yet                | `Unknown`                   | —      |

What it demonstrates:

- `p.Column` and `sdk.Object.Field` on an unstructured custom resource;
- semantic rendering only: text, `health`, `emphasis` — never colors;
- a **time-relative cell** (`Time` + `Template: "Synced ({age})"`): Vigie
  re-renders the age every second without calling the plugin again;
- graceful degradation: without the `k8s:read` permission the host sends
  references only and the column shows `Unknown`.

## Permissions

| Permission                           | Why                                   |
|--------------------------------------|---------------------------------------|
| `k8s:read:applications.argoproj.io`  | read `status.sync` and `status.health` |

## Build, test, install

```sh
make test   # sdktest fake host, no cluster needed
make build  # bin/argo-sync, the manifest's entrypoint
make dev    # vigie plugin install . --dev
```
