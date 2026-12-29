# Vigie plugin protocol — version 1

Status: **stable draft** for Vigie 0.6. This document is normative. The
reference implementation is the Go package
[`pkg/sdk/protocol`](../pkg/sdk/protocol); a test
(`pkg/sdk/protocol/spec_test.go`) checks that the method table of §16 and every JSON
example marked `params`/`result` agree with it. Design rationale:
[ADR 0006](adr/0006-plugin-protocol.md). Manifest format:
[`plugin-manifest.schema.json`](plugin-manifest.schema.json).

The key words MUST, MUST NOT, SHOULD, SHOULD NOT and MAY are to be
interpreted as described in RFC 2119.

## Contents

1. [Overview](#1-overview)
2. [Transport](#2-transport)
3. [Framing](#3-framing)
4. [Messages](#4-messages)
5. [Versioning](#5-versioning)
6. [Lifecycle](#6-lifecycle)
7. [Concurrency, cancellation and timeouts](#7-concurrency-cancellation-and-timeouts)
8. [Errors](#8-errors)
9. [Permissions](#9-permissions)
10. [Semantic rendering](#10-semantic-rendering)
11. [Hooks (Vigie → plugin)](#11-hooks-vigie--plugin)
12. [Host API (plugin → Vigie)](#12-host-api-plugin--vigie)
13. [The write flow](#13-the-write-flow)
14. [Limits](#14-limits)
15. [Robustness](#15-robustness)
16. [Method table](#16-method-table)
17. [Complete session example](#17-complete-session-example)

---

## 1. Overview

A Vigie plugin is a separate program that Vigie (the **host**) starts and
talks to over its standard input and output. The conversation is
**JSON-RPC 2.0**, framed like the Language Server Protocol, and
**bidirectional**:

- the host calls **hooks** on the plugin to compute a column, render a
  detail tab, preview and run an action, check objects against security
  rules…;
- the plugin calls the **host API** to read Kubernetes objects, write them,
  open a URL, show a notification…

The host checks every host API call against the **permissions** the user
granted at installation (§9), then against the user's own Kubernetes RBAC: a
plugin never does more than the user. Plugin writes go through the same
**preview, confirmation and audit** circuit as Vigie's native actions (§13).
Plugins never emit terminal escape sequences: they return text plus
**semantic attributes** that Vigie maps to the theme (§10).

### Plugin tiers

The protocol is the same for two runtime tiers declared in the manifest
(`runtime.type`):

| Tier | `runtime.type` | Process                                | Isolation |
|------|----------------|----------------------------------------|-----------|
| T2   | `rpc`          | native executable, user's OS privileges | **none**: permissions bound what the plugin can do *through Vigie*, not what the process can do on its own |
| T3   | `wasm`         | WebAssembly module run by Vigie (WASI preview 1, stdio) | real: the module reaches only the granted `fs:` paths and the host API; no sockets, no processes, no ambient environment |

Tier T1 (`runtime.type: command`, and the `plugins.commands` of
`config.yaml`) runs a command with templated arguments per action; it does
not speak this protocol.

T2 honesty, which hosts MUST state on the consent screen: a native plugin
runs with the user's privileges and could read `~/.kube/config` from disk.
Vigie never passes credentials to it (§2.1), and its permissions are
enforced for everything it does through Vigie, but the trust in a T2
plugin rests on its signature and its declared permissions.

### Terms

- **Kind ID**: how a resource kind is named everywhere in the protocol and
  the manifest: the plural resource name, followed by `.` and the API group
  for non-core groups — `pods`, `deployments.apps`,
  `applications.argoproj.io`. Grammar: lower-case DNS labels separated by
  dots (`KindIDPattern`). The version is never part of it.
- **Context**: a Kubernetes context name from the user's kubeconfig.
- **Contribution**: a column, action, detail tab, rule, findings provider,
  problem detector, command, view or status segment declared in the manifest
  (`contributes`), identified by its **contribution ID**.

## 2. Transport

### 2.1 Process

- The host starts the plugin **on first need** (a visible contribution, a
  command invoked…), not at Vigie's start-up.
- Working directory: the plugin's installation directory.
- Arguments: none.
- Environment: **filtered**. The host passes `PATH`, `HOME`, `USER`,
  `LANG`, `LC_*`, `TZ`, `TMPDIR`, `XDG_*` and the variables below, and
  nothing else — in particular never `KUBECONFIG`, cloud credentials or
  tokens. Exception: a plugin granted `kubeconfig` additionally receives
  `KUBECONFIG` (that permission is displayed as dangerous).

  | Variable                  | Value                                      |
  |---------------------------|--------------------------------------------|
  | `VIGIE_PLUGIN`            | the plugin name                            |
  | `VIGIE_PLUGIN_LOG_LEVEL`  | `debug`, `info`, `warn` or `error`         |
  | `VIGIE_VERSION`           | Vigie's version                            |

- **stdin**: messages from the host. **stdout**: messages to the host —
  nothing else may be written to it (the Go SDK redirects `os.Stdout` to
  stderr while serving). **stderr**: free-form logs, one line per record.
  The host prefixes each line with the plugin name and writes it to
  `vigie.log`; it reads at most 64 KiB/s, truncates lines to 4 KiB and drops
  the excess. The Go SDK writes JSON log records.

### 2.2 T3 (WebAssembly)

The module is a WASI preview 1 command (`_start`); stdin, stdout and stderr
are the WASI file descriptors 0, 1 and 2, with exactly the same framing.
One module serves every platform (`runtime.entrypoint: plugin.wasm`). What
differs from a process:

- **Environment**: the `VIGIE_*` variables above, plus `HOME` when the
  plugin was granted a `~`-relative `fs:` permission, and `GOGC` for the Go
  runtime. Nothing else.
- **Files**: only the paths of the granted `fs:` permissions, at the same
  path as on the host. `fs:read` paths are read-only; a symbolic link that
  leads out of a granted path is refused. The plugin's own directory is not
  visible.
- **Network**: no sockets. HTTP goes through `net/fetch` (§12.9), checked
  against the `network:` permissions (the Go SDK's `sdkhttp` package wraps
  it in an `http.Client`).
- **Processes**: none.
- **Memory**: at most 256 MiB.
- `kubeconfig` is meaningless here: a manifest asking for it is invalid.

A module that imports anything besides WASI preview 1 is refused.

## 3. Framing

Each message is a **frame**: a header section, an empty line, and a body.

```text
Content-Length: 44\r\n
\r\n
{"jsonrpc":"2.0","id":1,"method":"shutdown"}
```

Rules (both directions):

- Lines of the header section end with `\r\n` exactly (a bare `\n` is an
  error). The header section ends with an empty line. It is at most
  **1024 bytes** long, terminator included.
- Header names are case-insensitive; one space or tab after the `:` is
  optional, trailing spaces are ignored.
- `Content-Length` MUST appear exactly once: the body length in bytes, a
  decimal number of 1 to 10 digits without sign.
- `Content-Type` MAY appear once. When present it MUST be one of
  `application/vscode-jsonrpc; charset=utf-8` (also `charset=utf8`, or
  without charset) or `application/json; charset=utf-8` (same variants),
  compared case-insensitively and ignoring spaces.
- Any other header is an error.
- The body is a single JSON value encoded in UTF-8, at most
  **4 MiB** (4 194 304 bytes) by default; `initialize` announces the actual
  limit (`limits.maxMessageBytes`), which applies to both directions.

**Framing errors are fatal**: a malformed header, a missing or oversized
`Content-Length`, or a truncated body leaves the stream unsynchronised. The
receiver closes the connection: the host then treats the plugin as crashed
(§15).

A body that is framed correctly but is not valid JSON, or not a valid
message, is **not** fatal: the receiver answers with an error response
(`-32700` or `-32600`) whose `id` is the request's id when it could be read,
`null` otherwise, and carries on.

A sender MUST NOT send a message larger than the limit. If it would have to
(a result too large), it sends instead an error response with code
`MessageTooLarge` (`-32011`).

## 4. Messages

Messages are JSON-RPC 2.0 objects with the usual members, nothing more:

| Message      | Members                                                   |
|--------------|-----------------------------------------------------------|
| request      | `jsonrpc: "2.0"`, `id`, `method`, `params` (optional)      |
| notification | `jsonrpc: "2.0"`, `method`, `params` (optional) — no `id` |
| response     | `jsonrpc: "2.0"`, `id`, and exactly one of `result`, `error` |

- **Envelopes are strict**: an unknown top-level member, a wrong
  `jsonrpc` value, both `result` and `error`, or a request id that is not
  an integer or a string is an invalid message (`-32600`). `"id": null` is
  only valid in error responses to unreadable requests.
- **Ids**: integers (within ±2^53) or strings. The host uses increasing
  integers. Ids are unique among a sender's pending requests.
- **Batches** (JSON arrays) are **not supported**: the receiver answers one
  error `-32600` "batch requests are not supported" with `id: null`.
  Batching happens at the domain level instead (`columns/compute` and
  `security/check` take many objects at once).
- **`params`** is an object (or absent/`null` for methods without
  parameters). **`result`** is an object, or `null` for methods without a
  result.
- **Payloads are lenient**: inside `params` and `result`, receivers MUST
  ignore members they do not know. This is how the protocol adds optional
  fields without a version bump (§5). Absent optional members take their
  zero value (`""`, `0`, `false`, empty list).
- Strings are UTF-8. Timestamps are RFC 3339 strings in UTC
  (`"2026-12-06T10:00:00Z"`). Durations are integers suffixed with their
  unit in the member name (`timeoutSeconds`, `retryAfterMs`).
- Methods starting with `$/` are protocol-level; a receiver that does not
  know a `$/` notification ignores it.

## 5. Versioning

The protocol version is a single integer. This document describes
**version 1**.

- A host supports the **current version and the previous one**. It sends
  in `initialize` its preferred version (`protocol`) and every version it
  speaks (`supportedProtocols`).
- The plugin answers with the **highest version both sides speak**
  (`result.protocol`). If there is none, it answers `UnsupportedProtocol`
  (`-32012`); the host then reports the plugin as incompatible and does not
  restart it.
- The manifest's `protocol` is the version the plugin was built for; the
  host refuses to install a plugin whose `protocol` is outside the versions
  it speaks.
- **Additive changes** — a new optional member, a new hook a plugin
  declares in its capabilities, a new host method, a new error code, a new
  enumeration value the receiver can ignore — do **not** bump the version.
  Plugins MUST ignore unknown members and SHOULD treat unknown `health`
  values as `""`; hosts MUST answer unknown methods with `MethodNotFound`.
- Removing or changing the meaning of anything bumps the version.

## 6. Lifecycle

```text
host                                    plugin
 │  spawn (filtered env, cwd = plugin dir)  │
 │── initialize ───────────────────────────▶│
 │◀──────────────────────── result ─────────│  protocol, capabilities
 │── initialized (notification) ───────────▶│
 │◀═══════ hooks ⇄ host API, both ways ════▶│
 │── shutdown ─────────────────────────────▶│
 │◀──────────────────────── null ───────────│
 │── exit (notification) ──────────────────▶│  process exits 0
 │  (kill after 2 s if still running)       │
```

### 6.1 `initialize`

The first message, from the host. Before it completes, both sides answer
any other request with `NotInitialized` (`-32002`) and drop notifications.
A second `initialize` is answered with `InvalidRequest`.

<!-- params: initialize -->
```json
{
  "protocol": 1,
  "supportedProtocols": [1],
  "vigieVersion": "0.6.0",
  "plugin": {"name": "argo-sync", "version": "0.1.0"},
  "grantedPermissions": ["k8s:read:applications.argoproj.io"],
  "session": {
    "context": "prod-eu",
    "cluster": "gke_shop_europe-west1_prod",
    "namespace": "argocd",
    "readOnly": false,
    "protected": true
  },
  "theme": {"name": "vigie-dark", "dark": true, "highContrast": false, "ascii": false},
  "limits": {
    "maxMessageBytes": 4194304,
    "maxConcurrentRequests": 16,
    "maxWatches": 16,
    "hostApi": {"perSecond": 50, "burst": 100},
    "notify": {"perSecond": 1, "burst": 5},
    "maxBatchObjects": 500,
    "storageMaxValueBytes": 65536,
    "storageMaxTotalBytes": 1048576,
    "timeoutsMs": {"columns/compute": 500, "details/render": 2000}
  },
  "settings": {"refresh": "30s"}
}
```

- `grantedPermissions`: what the user granted (a subset of the manifest's
  `permissions`). The host enforces exactly these.
- `session`: the active context. `readOnly`: writes are refused (Vigie's
  read-only mode). `protected`: the context is marked protected (stronger
  confirmations, §13).
- `theme`: informational only — plugins never choose colours. `ascii`:
  the user disabled Unicode symbols; plugins SHOULD avoid non-ASCII
  decoration.
- `limits`: §14. `timeoutsMs` overrides the default deadline of hooks
  (§7.3); hooks absent from it use the defaults of §16.
- `settings`: the JSON object the user wrote for this plugin in
  `config.yaml` (`plugins.settings.<name>`), absent when there is none. The
  host passes it on unchecked: the plugin documents it, validates it, and
  reports a mistake as the error of its hooks. The host restarts the plugin
  when the settings change. They are configuration, not consent: a URL or a
  kind named there still needs its permission.

<!-- result: initialize -->
```json
{
  "protocol": 1,
  "plugin": {"name": "argo-sync", "version": "0.1.0"},
  "capabilities": {
    "columns": ["argo.sync"],
    "contextChanged": true
  }
}
```

`capabilities` lists the contribution IDs the plugin actually serves, per
contribution type (`columns`, `actions`, `detailTabs`, `rules`,
`findingsProviders`, `problemDetectors`, `commands`, `views`,
`statusSegments`), and
`contextChanged: true` if it wants `context/changed` notifications. The
host uses the **intersection** of the manifest and the capabilities:
declared but not served contributions are hidden (and logged); served but
undeclared ones are ignored (and logged) — the manifest is what the user
consented to.

### 6.2 `initialized`

Notification from the host once it has processed the `initialize` result.
The plugin MAY start calling the host API from then on (a host answers
calls received before it with `NotInitialized`). Params: none.

### 6.3 `shutdown` and `exit`

`shutdown` (request, no params, result `null`): the plugin stops accepting
new work, MAY finish in-flight requests, and answers. After it, both sides
answer requests other than `exit` with `NotInitialized`.

`exit` (notification, no params): the plugin exits — status 0 after a
`shutdown`, 1 otherwise. The host closes the plugin's stdin after sending
`exit`, and **kills the process 2 seconds** after sending `shutdown` if it
is still running. A plugin whose stdin reaches end-of-file exits
immediately.

### 6.4 Idle stop

The host stops (shutdown/exit) a plugin that has received no hook call for
**10 minutes** and holds no watch, and starts it again on next need. A
plugin MUST NOT rely on staying in memory: persistent state belongs in
`storage/*`.

### 6.5 Activation

A manifest may declare `activation.kinds`: the kinds the plugin is about,
such as the custom resources of an operator. In a cluster that serves none
of them (or where the user cannot list them), the host asks the plugin for
no column, finding or problem, so it does not start for that cluster. Its
views, commands, actions and detail tabs stay available: the user opens
them. Without `activation`, the plugin is asked everywhere.

`activation.onDemand: true` declares that the plugin keeps nothing in memory
that is long to get again. The host then stops it (`shutdown`) soon after
each use, instead of keeping it running for its problem detectors, findings
providers and status segments: about a second after a call made in the
background (`problems/detect`, `security/findings`, `status/render`), ten
seconds after `columns/compute`, two minutes after any other, and ten after
`action/preview`, whose confirmation may take time. It never does so while a
request is in flight in either direction, less than a second after a message,
or while a watch is open. What it answers in the background is refreshed
every 2 minutes at most, and such plugins are asked one after the other.

A plugin that remembers things can set it too: it keeps them with
`storage/set`, or holds a watch for as long as it must stay.

```yaml
activation:
  kinds: [clusters.postgresql.cnpg.io]
  onDemand: true
```

## 7. Concurrency, cancellation and timeouts

### 7.1 Concurrency

Both sides may have many requests in flight in both directions; responses
can arrive in any order. Requests MAY be processed concurrently.

**Notifications are processed in the order they are received** (a
`k8s/changed` never overtakes an earlier one). A receiver whose
notification backlog exceeds 1024 closes the connection.

A receiver MAY bound the number of requests it processes concurrently and
answer the excess with `RateLimited` (`-32008`). The host bounds the host
API at `limits.maxConcurrentRequests` (16); the Go SDK bounds hooks at 32.

A handler MAY call the other side while handling a request (for example,
`k8s/list` while computing `view/rows`).

### 7.2 Cancellation

`$/cancelRequest` (notification, either direction) asks the receiver to
abandon a request:

<!-- params: $/cancelRequest -->
```json
{"id": 42}
```

The receiver SHOULD stop the work and MUST still answer the request — with
`Cancelled` (`-32800`) if it stopped, or with the result if it had already
finished. Unknown ids are ignored. The host cancels hook requests when the
user leaves the screen that needed them, switches context, or when the
deadline expires. The Go SDK maps cancellation to the handler's
`context.Context`.

### 7.3 Timeouts

Every request has a **deadline**, listed per method in §16. Hosts and
plugins apply them as follows:

- **Hooks** (host → plugin): the host waits at most the deadline
  (`limits.timeoutsMs[method]` when set, otherwise §16), then sends
  `$/cancelRequest`, answers its own caller with `Timeout` (`-32005`), and
  discards the late response. A column cell shows `…` while pending and
  `?` after a timeout or an error; the UI never blocks on a plugin. The
  plugin SHOULD respect the same deadline (the Go SDK sets it on the
  handler's context).
- **User wait**: `action/run`, `command/run` and the host methods that may
  ask the user (`k8s/apply`, `k8s/patch`, `k8s/delete`, `k8s/exec`,
  `ui/confirm`) have a work deadline **plus** up to 5 minutes for a user
  decision. The default deadline of §16 is the sum; hosts SHOULD pause the
  work deadline while a confirmation is displayed.
- **Host API** (plugin → host): the host answers within the deadline of
  §16 or with `Timeout`. Plugins SHOULD use the same deadlines.

## 8. Errors

An error response carries `{"code", "message", "data"?}`. `message` is a
short English sentence for logs and toasts (hosts sanitise it, §10.5).
`data` is optional:

```json
{"code": -32001, "message": "k8s/patch requires permission k8s:write:deployments.apps",
 "data": {"permission": "k8s:write:deployments.apps"}}
```

| `data` member   | Meaning                                                    |
|-----------------|------------------------------------------------------------|
| `permission`    | the missing permission (`PermissionDenied`)                |
| `reason`        | a stable machine-readable reason (`Blocked`, `LimitExceeded`…) |
| `retryAfterMs`  | when to retry (`RateLimited`)                              |
| `limit`         | the limit that was hit (`LimitExceeded`, `MessageTooLarge`) |

Codes:

| Code     | Name                  | Meaning                                                          |
|----------|-----------------------|------------------------------------------------------------------|
| -32700   | `ParseError`          | the body is not valid JSON                                       |
| -32600   | `InvalidRequest`      | not a valid message (batches included); duplicate `initialize`   |
| -32601   | `MethodNotFound`      | unknown method, or a hook for a contribution the plugin does not serve |
| -32602   | `InvalidParams`       | params do not match the method                                   |
| -32603   | `InternalError`       | the callee failed (bug, panic, invalid output)                   |
| -32001   | `PermissionDenied`    | permission not granted (`data.permission`)                       |
| -32002   | `NotInitialized`      | before `initialize`/`initialized`, or after `shutdown`           |
| -32003   | `NotFound`            | object, watch or storage key not found                           |
| -32004   | `Forbidden`           | the **user's** RBAC denies it (API server 403)                   |
| -32005   | `Timeout`             | deadline exceeded                                                |
| -32006   | `ReadOnly`            | the session is read-only                                         |
| -32007   | `Rejected`            | the user declined a confirmation                                 |
| -32008   | `RateLimited`         | rate or concurrency limit (`data.retryAfterMs`)                  |
| -32009   | `InvalidTarget`       | unknown kind or context, object outside the request's scope      |
| -32010   | `Conflict`            | `resourceVersion` or server-side-apply conflict                  |
| -32011   | `MessageTooLarge`     | message or result over the size limit (`data.limit`)             |
| -32012   | `UnsupportedProtocol` | no protocol version in common                                    |
| -32013   | `LimitExceeded`       | quota exhausted: watches, storage, batch size (`data.limit`)     |
| -32014   | `Blocked`             | a guard rail forbids it (`data.reason`, e.g. `masked-secret-value`, `no-prompt`) |
| -32015   | `Unavailable`         | the cluster or the context is unreachable                        |
| -32800   | `Cancelled`           | cancelled by `$/cancelRequest`, a context switch or shutdown     |

Errors returned by a hook are shown to the user (the message, prefixed with
the plugin name) and logged; they never take Vigie down.

## 9. Permissions

### 9.1 Grammar

Permissions are strings declared in the manifest and granted by the user.
The full grammar is the regular expression `PermissionPattern` of
`pkg/sdk/protocol`, used verbatim by the manifest schema:

| Permission              | Grants                                                | Risk shown |
|-------------------------|-------------------------------------------------------|------------|
| `k8s:read:<kind>`       | `k8s/list`, `k8s/get`, `k8s/watch` of that kind; object content in hook payloads | low (`secrets`: medium) |
| `k8s:read:*`            | the same for every kind                               | high       |
| `k8s:write:<kind>`      | `k8s/apply`, `k8s/patch`, `k8s/delete` of that kind; **implies** `k8s:read:<kind>` | high |
| `k8s:write:*`           | the same for every kind                               | dangerous  |
| `k8s:exec`              | `k8s/exec` in any pod                                 | dangerous  |
| `k8s:logs`              | `k8s/logs` of any container                           | high       |
| `k8s:proxy:<pods\|services>:<port>` | `k8s/proxy` to that port of any pod, or of any service | high |
| `k8s:secrets:type=<type>` | unmasked values of the Secrets of that type only (needs `k8s:read:secrets` too) | high (`Opaque`, `kubernetes.io/*`: dangerous) |
| `k8s:secrets`           | unmasked values of every Secret (never implied, needs `k8s:read:secrets` too) | dangerous |
| `network:<url-prefix>`  | `net/fetch` and `ui/openURL` of URLs under the prefix | high       |
| `fs:read:<path>`        | T3: read access to the path                           | medium (`/`, `~`: high; credential directories such as `~/.kube`, `~/.ssh`: dangerous) |
| `fs:write:<path>`       | T3: write access to the path                          | high (`/`, `~`: dangerous) |
| `kubeconfig`            | receive `KUBECONFIG` (bypasses fine-grained control)  | dangerous  |
| `clipboard`             | `clipboard/write`                                     | medium     |
| `ui:notify`             | `ui/notify`                                           | low        |
| `ui:confirm`            | `ui/confirm`                                          | low        |

- `<kind>` is a kind ID (§1) or `*`. `k8s:read:argoproj.io/applications`
  is **invalid**: write `k8s:read:applications.argoproj.io`.
- `k8s:proxy` names one kind of target and one port
  (`k8s:proxy:pods:9187`): the user sees what is read, whatever the pod.
- `<url-prefix>` is `http://` or `https://`, a lower-case host name, an
  optional port, and an optional path (`network:https://grafana.example.com/d/`).
- `<type>` is the `type` of the Secret, compared exactly
  (`k8s:secrets:type=helm.sh/release.v1`). Ask for the type you need rather
  than for `k8s:secrets`: the user sees which Secrets you can read.
- `<path>` is absolute or `~`-relative, without `.` or `..` segments.
- `fs:*` permissions are **declared only** in T2 (shown at consent,
  informational: the process can access files anyway); the T3 runtime
  enforces them. `network:` permissions gate `net/fetch` and `ui/openURL`
  in both tiers; they bound a T3 module completely (it has no sockets),
  while a T2 process can open its own connections.

### 9.2 Checks

For every host API request, the host:

1. checks the method's permission (§16) against `grantedPermissions`, with
   the request's **kind** (`k8s/*`), **kind and port** (`k8s/proxy`) or
   **URL** (`ui/openURL`, `net/fetch`) as resource,
   and answers `PermissionDenied` with `data.permission` set to the exact
   missing permission otherwise;
2. validates the target (known kind and context, else `InvalidTarget`);
3. performs the call **with the user's credentials**, so the user's RBAC
   applies on top (`Forbidden`).

A request always names one kind: `*` is only valid in grants.

**URL prefix matching** (`network:`): the target URL matches when it has
the same scheme, the same host and port (host compared
case-insensitively), and a path equal to the prefix's path or continuing
it at a `/` boundary. `network:https://g.example/d` covers
`https://g.example/d`, `https://g.example/d/abc?x=1`, not
`https://g.example/dash` nor `https://g.example.evil.io/d`. Target URLs with
user info, `.`/`..` segments, encoded `/`, `.` or `\` (`%2f`, `%2e`,
`%5c`) or a backslash never match.

### 9.3 Object content in hook payloads

Hooks receive objects (§11). An object's **content** (`object` member) is
included only if the plugin holds `k8s:read` on its kind (directly,
through `k8s:write`, or through `*`); otherwise the plugin receives the
reference only (`kind`, `namespace`, `name`, `uid`, `resourceVersion`).
Plugins MUST degrade gracefully when content is absent.

### 9.4 Secret masking

Unless the plugin holds `k8s:secrets`, or `k8s:secrets:type=<type>` for
the Secret's own `type` (absent: `Opaque`), in every object Vigie sends —
host API results, watch events and hook payloads — whose kind is `secrets`:

- every value of `data` and `stringData` is replaced by the string
  `"••••••"` (six U+2022 BULLET; not valid base64, so it cannot be mistaken
  for data); keys stay visible;
- the `kubectl.kubernetes.io/last-applied-configuration` annotation is
  removed (it may contain the data in clear).

In every object, `metadata.managedFields` is removed.

A write (`k8s/apply`, `k8s/patch`) whose payload contains the masked value
anywhere is refused with `Blocked`, `data.reason: "masked-secret-value"`:
a plugin cannot overwrite a Secret with the mask by round-tripping it.

## 10. Semantic rendering

Plugins never send ANSI escape sequences, colours or layout. They send
text and semantic attributes; Vigie renders them with the theme.

### 10.1 Cell

Used by columns, view rows and status segments.

```json
{"text": "OutOfSync", "health": "warn", "attrs": ["emphasis"]}
```

| Member     | Type                  | Meaning                                         |
|------------|-----------------------|-------------------------------------------------|
| `text`     | string, one line      | the content                                     |
| `health`   | `""`, `ok`, `warn`, `bad`, `done` | semantic state, coloured by the theme (`""`: neutral) |
| `attrs`    | list of `emphasis`, `muted`, `code` | text styles                        |
| `time`     | RFC 3339 timestamp    | makes the cell time-relative (below)            |
| `template` | string, one line      | with `time`: text where `{age}` is replaced     |

**Time-relative cells.** With `time` set, Vigie renders the age of that
instant itself, in its own compact format (`45s`, `3m`, `2h`, `5d`), and
keeps it up to date every second **without calling the plugin again**.
With `template`, `{age}` (at most once) is replaced by the age:
`{"text": "Synced", "time": "2026-12-06T10:00:00Z", "template": "Synced ({age})"}`
renders `Synced (3m)`. `text` is the fallback where ages are not rendered
(exports). `template` without `time` is invalid.

Health semantics: `ok` running/healthy/synced; `warn` degraded, pending,
drifting — needs attention; `bad` failed, broken; `done` completed or
intentionally inactive (succeeded jobs, suspended apps).

### 10.2 Details

The content of a detail tab: titled sections of key/value fields and/or
preformatted text.

```json
{
  "sections": [
    {"title": "Sync", "fields": [
      {"key": "Status", "value": "OutOfSync", "health": "warn"},
      {"key": "Revision", "value": "4f2a9c1", "attrs": ["code"]},
      {"key": "Last sync", "value": "2026-12-06T10:00:00Z", "time": "2026-12-06T10:00:00Z", "template": "{age} ago"},
      {"key": "Repository", "value": "https://git.example/shop", "url": "https://git.example/shop"},
      {"key": "Destination", "value": "shop/payments",
       "link": {"kind": "namespaces", "name": "shop"}}
    ]},
    {"title": "Message", "text": "ComparisonError: rpc error: code = Unknown\n  desc = ..."}
  ]
}
```

A field has `key`, `value` (one line), optional `health`, `attrs`,
`time`/`template` (as cells), and at most one of:

- `link`: a reference (§11.1) Vigie navigates to on Enter;
- `url`: opened with Enter only if a `network:` permission of the plugin
  covers it (same check as `ui/openURL`); otherwise shown as text.

A section's `text` is multi-line, preformatted, displayed in a monospace
block (no wrapping changes).

`"refreshSeconds": 5` beside `sections` asks the host to render the tab
again after this delay, as long as it is shown (at most 3600). Use it when
the content comes from work going on in the background ("verifying…"), or
from more than the object of the tab; leave it out otherwise.

### 10.3 Previews, results, findings

- `Preview` (`action/preview`): `summary` (multi-line) and optional `diff`.
- `RunResult` (`action/run`, `command/run`): `message` (one line, shown in a
  toast) and optional `output` (multi-line, shown in an output panel).
- `Finding` (§11.6): `title` one line, `detail` and `fix` multi-line (`fix`
  is typically a YAML snippet).

Diffs are plain text, one line per line, each starting with `+`, `-` or a
space. Diffs computed by Vigie (dry runs, write confirmations) are in
Vigie's own format; plugins MUST treat them as opaque display text.

### 10.4 Text rules

- **One-line** strings (`text`, `template`, `key`, `value`, `title`,
  `message`…) MUST NOT contain C0 controls except tab, DEL, C1 controls
  (U+0080–U+009F) or the bidirectional overrides and isolates (U+202A–U+202E,
  U+2066–U+2069, U+200E, U+200F, U+061C).
- **Multi-line** strings (`summary`, `diff`, `output`, `detail`, `fix`,
  section `text`) MAY also contain `\n` and tab.
- All strings MUST be valid UTF-8.

The Go SDK refuses to send invalid output: the hook fails with
`InternalError` "invalid output: …" instead.

### 10.5 Host obligations

Hosts MUST NOT trust plugin output. Before display, the host **sanitises**
every plugin string (invalid UTF-8 → U+FFFD; in one-line strings, newlines
and tabs → spaces; forbidden characters removed) and **truncates** it: cells
and titles to 256 runes, field values to 4096 runes, multi-line blocks to
1 MiB, error messages to 512 runes (`SanitizeLine`, `SanitizeBlock`). Values
outside an enumeration (`health`, `attrs`, `severity`) are rendered as
neutral.

## 11. Hooks (Vigie → plugin)

A hook is only called for contributions both declared in the manifest and
reported in `capabilities`. Every hook's params carry the contribution ID
and the `context` it applies to; when the plugin calls the host API while
handling a hook, it SHOULD pass the same `context` (the Go SDK does it
automatically). A hook for an unknown contribution ID is answered with
`MethodNotFound`.

### 11.1 Objects and references

A **reference** names an object:

```json
{"kind": "deployments.apps", "namespace": "shop", "name": "api", "uid": "6f1c…"}
```

`namespace` is absent for cluster-scoped kinds; `uid` is present when
known. An **object** is a reference plus `resourceVersion` and, when the
plugin may read the kind (§9.3), `object`: the full Kubernetes object as
JSON, Secret-masked (§9.4), without `managedFields`.

```json
{"kind": "pods", "namespace": "shop", "name": "api-7d9-x2", "uid": "p-1",
 "resourceVersion": "48213",
 "object": {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "api-7d9-x2"}, "status": {"phase": "Running"}}}
```

### 11.2 `columns/compute`

Values of a column for a **batch** of rows of the column's kind.

<!-- params: columns/compute -->
```json
{
  "column": "argo.sync",
  "context": "prod-eu",
  "kind": "applications.argoproj.io",
  "objects": [
    {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "payments", "uid": "a1",
     "resourceVersion": "981", "object": {"status": {"sync": {"status": "OutOfSync"}}}},
    {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "cart", "uid": "a2",
     "resourceVersion": "977", "object": {"status": {"sync": {"status": "Synced"}}}}
  ]
}
```

<!-- result: columns/compute -->
```json
{
  "values": {
    "a1": {"text": "OutOfSync", "health": "warn", "attrs": ["emphasis"]},
    "a2": {"text": "Synced", "health": "ok", "time": "2026-12-06T10:00:00Z", "template": "Synced ({age})"}
  },
  "maxAgeSeconds": 30
}
```

- `values` is keyed by `uid`. Missing uids render as empty cells; uids not
  in the batch are ignored.
- **Caching**: the host caches each cell by `(column, uid,
  resourceVersion)` and only sends rows whose cache entry is missing or
  stale, so a plugin is called again for an object only when it changed.
  `maxAgeSeconds` > 0 additionally expires the batch's cells after that
  long (for values that depend on something else than the object).
- Batches hold at most `limits.maxBatchObjects` objects (500). The host
  calls for the visible rows first.
- Deadline 500 ms: this hook is on the rendering path. Do the expensive
  work in the background (watches, storage) and answer from memory.
- `fields` on the column in the manifest (`fields: [metadata.name]`)
  reduces each `object` to these paths, as in `k8s/list` (§12.1), besides
  `apiVersion`, `kind`, `metadata.name` and `metadata.namespace`. A column
  that only needs the name of the row, or its labels, should declare them:
  encoding 10 000 whole pods for it costs the host more than the plugin's
  answer.

### 11.3 `details/render`

Content of a detail tab for one object.

<!-- params: details/render -->
```json
{
  "tab": "argo.history",
  "context": "prod-eu",
  "object": {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "payments", "uid": "a1",
             "resourceVersion": "981", "object": {"status": {"history": []}}}
}
```

<!-- result: details/render -->
```json
{
  "sections": [
    {"title": "History", "fields": [
      {"key": "4f2a9c1", "value": "deployed by jane", "time": "2026-12-06T10:00:00Z", "template": "{age} ago"}
    ]}
  ]
}
```

The host calls it again when the object's `resourceVersion` changes while
the tab is open.

**Tabs of view rows.** A tab declared with `views` is shown for the rows of
those views (§11.9), in a detail panel beside the view. `view` and `row` are
then set, `row` being the row as `view/rows` returned it; `object` is the
object behind the row (its `ref`), without content if the plugin may not
read it, and with empty members when the row has no `ref`:

```json
{
  "tab": "helm.values",
  "context": "prod-eu",
  "view": "helm.releases",
  "row": {"id": "shop/api", "cells": {"name": {"text": "api"}}},
  "object": {"kind": "", "name": ""}
}
```

The host calls it again when the row changes.

### 11.4 `action/preview` and `action/run`

An action declared in the manifest (`contributes.actions`) on one object,
or several when it declares `multi: true`. The confirmation is **always
the host's job**; the complete flow is §13.

<!-- params: action/preview -->
```json
{
  "action": "ops.ack",
  "context": "prod-eu",
  "kind": "deployments.apps",
  "targets": [
    {"kind": "deployments.apps", "namespace": "shop", "name": "api", "uid": "d1", "resourceVersion": "5531",
     "object": {"metadata": {"name": "api", "annotations": {}}}}
  ],
  "params": {"note": "looking into it"}
}
```

`params` holds the values of the action's declared `params`, entered by
the user. The preview result:

<!-- result: action/preview -->
```json
{
  "summary": "Annotate api as acknowledged by jane",
  "diff": " metadata:\n   annotations:\n+    ops.example.com/acknowledged-by: jane\n"
}
```

A plugin that does not implement a preview returns a generic summary (the
Go SDK does: "ops.ack on deployments.apps/shop/api"). Preview hooks MUST
NOT have side effects; they MAY call the host API with `dryRun: true`.

`action/run` has the same params plus `runToken`:

<!-- params: action/run -->
```json
{
  "action": "ops.ack",
  "context": "prod-eu",
  "kind": "deployments.apps",
  "targets": [{"kind": "deployments.apps", "namespace": "shop", "name": "api", "uid": "d1", "resourceVersion": "5531"}],
  "params": {"note": "looking into it"},
  "runToken": "rt_5d0c6b2f8a7e41b3a1c9e2d4f6a8b0c2"
}
```

<!-- result: action/run -->
```json
{"message": "Acknowledged api", "output": ""}
```

`message` is shown in a toast, `output` (if any) in an output panel. An
error result is shown as an error toast.

**Actions on view rows.** An action declared with `views` applies to the
rows of those views (§11.9), and goes through the same flow. `view` and
`rows` are then set, `rows` being the selected rows as `view/rows` last
returned them. `targets` are the objects behind the rows that have a `ref`:
they may be of several kinds (`kind` is then empty), or none. They are the
**confirmed targets** of §13: Vigie lists them in the confirmation, and a
write on any other object is confirmed separately.

```json
{
  "action": "helm.rollback",
  "context": "prod-eu",
  "kind": "deployments.apps",
  "view": "helm.releases",
  "rows": [{"id": "shop/api", "cells": {"name": {"text": "api"}},
            "ref": {"kind": "deployments.apps", "namespace": "shop", "name": "api"}}],
  "targets": [{"kind": "deployments.apps", "namespace": "shop", "name": "api", "uid": "d1", "resourceVersion": "5531"}]
}
```

If a refresh made a row disappear, or point at another object, between the
selection and the run, Vigie refuses the action.

### 11.5 `command/run`

A palette command (`contributes.commands`). There is no up-front
confirmation: every write the command makes is confirmed individually
(§13).

<!-- params: command/run -->
```json
{
  "command": "argo.refresh-all",
  "context": "prod-eu",
  "namespace": "argocd",
  "kind": "applications.argoproj.io",
  "selection": [{"kind": "applications.argoproj.io", "namespace": "argocd", "name": "payments", "uid": "a1"}],
  "runToken": "rt_0b3f9e17c6d24a58b1e0f2a3c4d5e6f7"
}
```

`namespace` is the current namespace (absent: all namespaces), `kind` and
`selection` the current list and its selected rows, if any. Result: a
`RunResult` as for `action/run`.

<!-- result: command/run -->
```json
{"message": "Refreshed 12 applications"}
```

### 11.6 `security/check`

Evaluate one rule (`contributes.rules`) on a batch of objects of the rule's
kinds.

<!-- params: security/check -->
```json
{
  "rule": "policy.team-label",
  "context": "prod-eu",
  "objects": [
    {"kind": "pods", "namespace": "shop", "name": "api-7d9-x2", "uid": "p1", "resourceVersion": "48213",
     "object": {"metadata": {"name": "api-7d9-x2", "labels": {"app": "api"}}}}
  ]
}
```

<!-- result: security/check -->
```json
{
  "findings": [
    {"ruleId": "policy.team-label", "severity": "medium",
     "target": {"kind": "pods", "namespace": "shop", "name": "api-7d9-x2", "uid": "p1"},
     "title": "api-7d9-x2 has no \"team\" label",
     "detail": "Every workload must name its owning team.",
     "fix": "metadata:\n  labels:\n    team: <your-team>"}
  ]
}
```

- Severities: `info`, `low`, `medium`, `high`, `critical`.
- `ruleId` defaults to the rule's ID. A finding's `target` MUST be one of
  the batch's objects; the host drops others.
- The host caches findings by `(rule, uid, resourceVersion)` like columns,
  and shows them in the security panel next to Vigie's own rules.
- `fields` on the rule in the manifest reduces the objects as for columns
  (§11.2).

### 11.7 `security/findings`

Pull-based findings from a provider (`contributes.findingsProviders`), for
findings that do not derive from a single object (an external scanner, an
admission log…). Called when the security panel opens and on refresh.

<!-- params: security/findings -->
```json
{"provider": "trivy.vulns", "context": "prod-eu", "namespace": "shop"}
```

<!-- result: security/findings -->
```json
{
  "findings": [
    {"ruleId": "CVE-2026-1234", "severity": "high",
     "target": {"kind": "deployments.apps", "namespace": "shop", "name": "api"},
     "title": "openssl 3.0.13 is vulnerable (CVE-2026-1234)"}
  ]
}
```

`ruleId` defaults to the provider's ID; `namespace` absent means all
namespaces.

### 11.8 `problems/detect`

What is wrong according to the plugin (`contributes.problemDetectors`),
for the Problems view: failed releases, degraded applications, budgets
exceeded. Vigie already reports the usual failures of built-in kinds and of
well-known operators; a detector adds what only the plugin knows.

<!-- params: problems/detect -->
```json
{"detector": "helm.failed", "context": "prod-eu", "namespace": "shop"}
```

<!-- result: problems/detect -->
```json
{
  "problems": [
    {"severity": "critical",
     "target": {"kind": "deployments.apps", "namespace": "shop", "name": "api"},
     "status": "Release failed",
     "message": "helm upgrade api failed: timed out waiting for the condition",
     "since": "2026-12-06T10:00:00Z"}
  ]
}
```

- `namespace` absent means the whole cluster. Problems in another namespace
  are dropped.
- `target` is an existing object of a kind the cluster serves: Enter opens
  it. `severity` is `critical` (broken now) or `warning` (degraded, at
  risk). `status` is a short label, `message` one line.
- Each object is listed once: if Vigie (or another plugin) already reports
  it, the more severe problem is kept, Vigie's own at equal severity.
- The host calls it in the background while something shows problems (the
  status bar does, all the time), unless the plugin is dormant in the
  cluster (§6.5), at most every 30 s, and serves the last
  answer meanwhile, also when a call fails. At most 500 problems are kept
  per detector.

### 11.9 `view/rows`

Rows of a view (`contributes.views`), a list screen whose columns the
manifest declares.

<!-- params: view/rows -->
```json
{"view": "argo.apps", "context": "prod-eu", "namespace": "argocd"}
```

<!-- result: view/rows -->
```json
{
  "rows": [
    {"id": "a1", "health": "warn",
     "cells": {"name": {"text": "payments"}, "sync": {"text": "OutOfSync", "health": "warn"}},
     "ref": {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "payments"}}
  ]
}
```

`id` is stable across calls (selection is kept by id). `cells` is keyed by
the view's declared column IDs; others are ignored. `ref`, if set, makes
the row navigable (Enter opens the object) and gives it the object's
actions. When the plugin declares actions or detail tabs for the view
(`views` in the manifest), those apply to the rows instead; Enter still
opens the object behind the row. The host polls while the view is open
(every 5 s, or on demand).

### 11.10 `status/render`

A segment of the status bar (`contributes.statusSegments`).

<!-- params: status/render -->
```json
{"segment": "pager.incidents", "context": "prod-eu", "namespace": "shop"}
```

<!-- result: status/render -->
```json
{"cell": {"text": "2 incidents", "health": "bad"}}
```

Called on context or namespace change and every `refreshSeconds` of the
segment (manifest; default 30 s, 5 s minimum, 0 = only on change).

### 11.11 `context/changed`

Notification sent to plugins that reported `contextChanged: true`, after
the user switched context or namespace.

<!-- params: context/changed -->
```json
{"session": {"context": "staging", "namespace": "shop", "readOnly": false, "protected": false}}
```

All watches of the previous context have been closed (§12.3) before this
notification is sent; in-flight hooks for the previous context are
cancelled.

## 12. Host API (plugin → Vigie)

Every method below is a request. The permission each needs and its
deadline are in §16; the checks are in §9.2. Kubernetes methods take an
optional `context`: absent or empty means the session's active context;
any other value MUST be a context currently open in Vigie, otherwise
`InvalidTarget`.

### 12.1 `k8s/list`

<!-- params: k8s/list -->
```json
{"context": "prod-eu", "kind": "pods", "namespace": "shop",
 "labelSelector": "app=api,tier!=cache", "fieldSelector": "status.phase=Running", "limit": 200}
```

<!-- result: k8s/list -->
```json
{
  "items": [
    {"kind": "pods", "namespace": "shop", "name": "api-7d9-x2", "uid": "p1", "resourceVersion": "48213",
     "object": {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "api-7d9-x2", "namespace": "shop"}}}
  ],
  "resourceVersion": "48250",
  "continue": "eyJ2IjoibWV0YS5rOHMuaW8vdjEiLCJydiI6NDgyNTB9"
}
```

`namespace` absent: all namespaces (or the kind is cluster-scoped).
Selectors use Kubernetes syntax. `limit` (≤ 500, default 500) and
`continue` page through results; a non-empty `continue` in the result
means more pages. The host MAY answer from its informer cache.

`"metadataOnly": true` returns objects reduced to `apiVersion`, `kind` and
`metadata` (without the last-applied annotation). Use it when names, labels
or ages are enough: the content is then not even read from the API server,
which matters for large objects (a page must fit in one message, §14).

`"fields": ["spec.containers.resources", "status.phase"]` returns objects
reduced to these paths (at most 32), besides `apiVersion`, `kind`,
`metadata.name` and `metadata.namespace`. A path goes through lists:
`spec.containers.name` is the name of every container. Use it to read a
little of many objects. A host that does not know `fields` returns whole
objects.

### 12.2 `k8s/get`

<!-- params: k8s/get -->
```json
{"kind": "secrets", "namespace": "shop", "name": "db"}
```

<!-- result: k8s/get -->
```json
{"object": {"kind": "secrets", "namespace": "shop", "name": "db", "uid": "s1", "resourceVersion": "77",
            "object": {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "db"},
                       "data": {"password": "••••••"}}}}
```

`NotFound` if the object does not exist.

`"live": true` reads the API server even when Vigie has the object in its
cache. The cache may be a moment late and leaves out the last-applied
annotation: use it to compute a write, or to compare an object with what was
applied.

### 12.3 `k8s/watch`, `k8s/changed`, `k8s/unwatch`

<!-- params: k8s/watch -->
```json
{"kind": "applications.argoproj.io", "namespace": "argocd", "labelSelector": "team=core", "skipInitial": false}
```

<!-- result: k8s/watch -->
```json
{"watchId": "w1"}
```

Events arrive as `k8s/changed` notifications. Unless `skipInitial` is
true, the first notification(s) carry an `added` event for every existing
object. The host coalesces events (at most 256 per notification, sent at
most every 100 ms) and MAY send `k8s/changed` for a watch **before** the
`k8s/watch` response reaches the plugin: plugins MUST buffer events of a
`watchId` they do not know yet (the Go SDK does).

<!-- params: k8s/changed -->
```json
{
  "watchId": "w1",
  "events": [
    {"type": "modified", "object": {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "payments",
                                    "uid": "a1", "resourceVersion": "982",
                                    "object": {"status": {"sync": {"status": "Synced"}}}}},
    {"type": "deleted", "object": {"kind": "applications.argoproj.io", "namespace": "argocd", "name": "old", "uid": "a9"}}
  ]
}
```

Event types: `added`, `modified`, `deleted`. A watch ends with a final
notification `{"watchId": "w1", "closed": true}`, optionally with an
`error` object (§8): on context switch (`Cancelled`), when the cluster
becomes unreachable (`Unavailable`), or when the plugin falls behind
(`LimitExceeded`, reason `slow-consumer`). The plugin re-watches if it
still needs to. At most `limits.maxWatches` (16) watches per plugin;
beyond, `LimitExceeded`.

`k8s/unwatch` stops a watch (result `null`; `NotFound` for an unknown or
already closed watch):

<!-- params: k8s/unwatch -->
```json
{"watchId": "w1"}
```

### 12.4 `k8s/patch`, `k8s/apply`, `k8s/delete`

Plugin writes. They **always** go through Vigie's write circuit: guard
rails, host-computed diff, confirmation unless covered by an action's
confirmation, audit (§13). All three accept the write options:

| Member     | Meaning                                                              |
|------------|----------------------------------------------------------------------|
| `reason`   | one line shown in the confirmation and recorded in the audit log     |
| `dryRun`   | server-side dry run: nothing is written, no confirmation, no audit; the result carries Vigie's diff |
| `runToken` | the `runToken` of the `action/run` or `command/run` being handled (the Go SDK sets it) |

<!-- params: k8s/patch -->
```json
{
  "kind": "deployments.apps", "namespace": "shop", "name": "api",
  "patchType": "merge",
  "patch": {"metadata": {"annotations": {"ops.example.com/acknowledged-by": "jane"}}},
  "resourceVersion": "5531",
  "reason": "Acknowledge shop/api",
  "runToken": "rt_5d0c6b2f8a7e41b3a1c9e2d4f6a8b0c2"
}
```

`patchType`: `merge` (RFC 7386), `json` (RFC 6902) or `strategic`
(Kubernetes strategic merge patch, built-in kinds only). `patch` is the
patch document as JSON. `resourceVersion`, if set, is a precondition
(`Conflict` if the object changed). `"subresource": "status"` patches the
status of the object, which the API server ignores in a patch of the object
itself.

<!-- params: k8s/apply -->
```json
{
  "kind": "configmaps",
  "object": {"apiVersion": "v1", "kind": "ConfigMap",
             "metadata": {"name": "feature-flags", "namespace": "shop"}, "data": {"checkout-v2": "on"}},
  "force": false,
  "reason": "Enable checkout-v2"
}
```

Server-side apply with field manager `vigie-plugin-<plugin name>`. `force`
takes ownership of conflicting fields (otherwise `Conflict`).

<!-- params: k8s/delete -->
```json
{"kind": "pods", "namespace": "shop", "name": "api-7d9-x2", "propagation": "Background", "reason": "Restart api"}
```

`propagation`: `Background` (default), `Foreground` or `Orphan`.

The result of the three methods:

<!-- result: k8s/patch -->
```json
{
  "outcome": "applied",
  "object": {"kind": "deployments.apps", "namespace": "shop", "name": "api", "uid": "d1", "resourceVersion": "5532",
             "object": {"metadata": {"name": "api"}}},
  "diff": " metadata:\n   annotations:\n+    ops.example.com/acknowledged-by: jane\n"
}
```

`outcome`: `applied`, `unchanged` (nothing to change: no confirmation, no
audit), `deleted` or `dryRun`. `object` is the resulting object (absent for
deletions), `diff` Vigie's diff.

### 12.5 `k8s/exec`

Runs a command in a container and returns its output (not interactive).

<!-- params: k8s/exec -->
```json
{"namespace": "shop", "pod": "api-7d9-x2", "container": "api",
 "command": ["cat", "/etc/app/config.yaml"], "stdin": "", "timeoutSeconds": 20,
 "reason": "Show the effective configuration"}
```

<!-- result: k8s/exec -->
```json
{"stdout": "listen: :8080\n", "stderr": "", "exitCode": 0, "truncated": false}
```

`command` is an argv, never interpreted by a shell. Refused in read-only
sessions (`ReadOnly`); confirmed by the user on protected contexts; always
audited.
`timeoutSeconds` defaults to and is capped at 60. Each stream is capped at
1 MiB (`truncated`).

### 12.6 `ui/notify`

<!-- params: ui/notify -->
```json
{"level": "success", "message": "Acknowledged api"}
```

A toast, prefixed with the plugin name. `level`: `info` (default),
`success`, `warn`, `error`. One line. Rate-limited (§14). Result `null`.

### 12.7 `ui/confirm`

<!-- params: ui/confirm -->
```json
{"title": "Delete the cached report?", "message": "It will be rebuilt on next refresh.", "destructive": false}
```

<!-- result: ui/confirm -->
```json
{"confirmed": true}
```

A yes/no prompt labelled with the plugin's name. `confirmed` is `false` if
the user declines, dismisses it or does not answer within 5 minutes.
**It never replaces the confirmation of a write**: writes are confirmed by
the host whatever the plugin asked before.

### 12.8 `ui/openURL`

<!-- params: ui/openURL -->
```json
{"url": "https://grafana.example.com/d/k8s-workload?var-namespace=shop&var-workload=api"}
```

Opens the URL with the system's opener and shows it in a toast. Requires a
`network:` permission whose prefix covers the URL (§9.2); only `http` and
`https`. Result `null`.

### 12.9 `net/fetch`

<!-- params: net/fetch -->
```json
{"method": "GET", "url": "https://prometheus.example.com/api/v1/query?query=up",
 "headers": {"Accept": "application/json"}, "timeoutSeconds": 5}
```

<!-- result: net/fetch -->
```json
{"status": 200, "url": "https://prometheus.example.com/api/v1/query?query=up",
 "headers": {"Content-Type": ["application/json"]}, "body": "eyJzdGF0dXMiOiJzdWNjZXNzIn0="}
```

Performs one HTTP request from Vigie, the only network access of a T3
module. Requires a `network:` permission whose prefix covers the URL
(§9.2); **each redirect is checked again**, and one that leaves the granted
prefixes fails with `PermissionDenied`.

- `method` defaults to `GET`. `body` is base64, both ways, at most 2 MiB
  (`LimitExceeded` beyond).
- `timeoutSeconds` is at most 30 (the default).
- Vigie sets `User-Agent: vigie-plugin/<name>`, and refuses headers that
  change how the request is sent (`Host`, `Connection`, `Proxy-*`…). It
  uses the user's proxy settings, and never adds credentials or cookies.
- A host **name** that resolves to a loopback or link-local address is
  refused with `Blocked` (a name cannot be used to reach local services or a cloud
  metadata endpoint); write the address, or `localhost`, in the permission
  to allow it.
- An HTTP error status is a normal result. A request that cannot be
  performed answers `Unavailable` or `Timeout`.

### 12.10 `clipboard/write`

<!-- params: clipboard/write -->
```json
{"text": "kubectl -n shop rollout restart deployment/api"}
```

At most 1 MiB. Vigie uses the system clipboard or OSC 52. Result `null`.

### 12.11 `storage/get`, `storage/set`, `storage/delete`

A private key-value store per plugin, persisted by Vigie in
`$XDG_DATA_HOME/vigie/plugins/<name>/state`. No permission needed. Keys
match `^[A-Za-z0-9._-]{1,128}$` (else `InvalidParams`); values are any JSON
value.

<!-- params: storage/set -->
```json
{"key": "last-sync", "value": {"at": "2026-12-06T10:00:00Z", "apps": 12}}
```

<!-- params: storage/get -->
```json
{"key": "last-sync"}
```

<!-- result: storage/get -->
```json
{"found": true, "value": {"at": "2026-12-06T10:00:00Z", "apps": 12}}
```

<!-- params: storage/delete -->
```json
{"key": "last-sync"}
```

`storage/set` and `storage/delete` return `null`; deleting a missing key is
not an error. A value over `limits.storageMaxValueBytes` (64 KiB), or a set
that would bring the total over `limits.storageMaxTotalBytes` (1 MiB),
fails with `LimitExceeded`.

### 12.12 `k8s/logs`

The end of the logs of a container, as text (not followed).

<!-- params: k8s/logs -->
```json
{"namespace": "falco", "pod": "falco-x2k9d", "container": "falco",
 "tailLines": 500, "sinceTime": "2026-12-06T10:00:00Z", "timestamps": true}
```

<!-- result: k8s/logs -->
```json
{"text": "2026-12-06T10:00:03.1Z {\"rule\":\"Terminal shell in container\"}\n", "truncated": false}
```

`container` may be left out when the pod has only one. `tailLines` defaults
to 500 and is capped at 10000. `sinceTime` has a precision of one second:
expect to read a few lines twice. `previous` reads the previous run of the
container. The text is capped at 1 MiB; its beginning is then left out
(`truncated`).

### 12.13 `k8s/proxy`

An HTTP GET to a port of a pod or a service, through the API server's
`proxy` subresource, with the user's credentials: the user needs `get` on
`pods/proxy` or `services/proxy` (`Forbidden` otherwise).

<!-- params: k8s/proxy -->
```json
{"kind": "pods", "namespace": "shop", "name": "db-1", "port": 9187,
 "path": "/metrics", "query": {"name[]": "cnpg_pg_replication_lag"}}
```

<!-- result: k8s/proxy -->
```json
{"status": 200, "contentType": "text/plain; version=0.0.4", "body": "Y25wZ19wZ19yZXBsaWNhdGlvbl9sYWcgMAo="}
```

`kind` is `pods` or `services`. `https: true` talks TLS to the port; the API
server does not check the certificate. `path` starts with `/`, without a
query, escapes or dot segments (`InvalidParams`). `body` is base64, at most
2 MiB (`LimitExceeded`). Redirects are never followed: they are results, as
is every status the pod or service answers. An error of the API server
itself is an error (`Forbidden`, `NotFound`, `Unavailable` when nothing
listens).

### 12.14 `sigstore/verify`

<!-- params: sigstore/verify -->
```json
{"bundle": {"mediaType": "application/vnd.dev.sigstore.bundle.v0.3+json", "verificationMaterial": {}, "dsseEnvelope": {}},
 "artifactDigest": "sha256:9b2cd3e0f4b1a1d0c7b6e1f7a3d2c4b5e6f708192a3b4c5d6e7f8091a2b3c4d5"}
```

<!-- result: sigstore/verify -->
```json
{"verified": true, "signedAt": "2026-11-03T09:12:44Z",
 "certificate": {"identity": "https://github.com/acme/api/.github/workflows/release.yaml@refs/tags/v1.4.0",
  "issuer": "https://token.actions.githubusercontent.com",
  "sourceRepository": "https://github.com/acme/api", "sourceDigest": "4f1c0e2a9d"}}
```

Verifies a keyless Sigstore signature in Vigie, with the trusted root it
uses for plugin signatures (the public instance, kept up to date with TUF,
or `VIGIE_SIGSTORE_TRUSTED_ROOT`). A plugin need not embed a Sigstore
library, which would make its module several times larger. No permission
is needed: it reads nothing of the cluster and sends nothing of the plugin.

- `bundle` is a Sigstore bundle in its JSON form, from v0.1 (the old
  annotations of cosign fit in one), at most 1 MiB. What it signs is
  `artifact` (base64, at most 2 MiB) or `artifactDigest`
  (`sha256:<hex>`), one of them.
- The policy is the default of `cosign verify`: a certificate from a
  trusted Fulcio with a certificate transparency timestamp, an entry in a
  trusted Rekor log, at least one verified timestamp while the
  certificate was valid. **No identity is checked**: `certificate` says
  whose signature it is, the plugin decides whether to trust it.
- A signature that does not verify is a result: `verified` false and
  `reason`. A bundle signed with a key answers `reason` `"not a keyless
  signature"`: the plugin checks it with the keys it knows.
- When Vigie has no trusted root (offline, first run), the call fails with
  `Unavailable`: that says nothing of the signature.

## 13. The write flow

Writes by plugins follow the same circuit as Vigie's native actions:
**preview, confirmation, audit**, honouring read-only mode and protected
contexts. Confirmation is **always the host's job**: a plugin never asks
for it itself and cannot skip it.

### 13.1 Actions

```text
user        host                                      plugin
 │ triggers  │                                          │
 │ action ──▶│ read-only session? action declares       │
 │           │ writes/destructive → refused, stop       │
 │           │── action/preview ───────────────────────▶│
 │           │◀── k8s/patch {dryRun: true} ─────────────│  optional
 │           │── {outcome: dryRun, diff} ──────────────▶│
 │           │◀── {summary, diff} ──────────────────────│
 │◀ confirm ─│ shows: plugin, action, targets, summary, │
 │  dialog   │ Vigie's dry-run diffs (protected context:│
 │           │ type the context name to confirm)        │
 │ declines ▶│ stop: action/run is never called         │
 │ confirms ▶│ creates runToken (scope = targets)       │
 │           │── action/run {runToken} ────────────────▶│
 │           │◀── k8s/patch {runToken} ─────────────────│  covered: no prompt
 │           │    write, audit (source plugin:<name>)   │
 │           │── {outcome: applied, diff} ─────────────▶│
 │           │◀── k8s/patch other object {runToken} ────│  not previewed
 │◀ confirm ─│ shows Vigie's diff of that write         │
 │           │── Rejected / applied ───────────────────▶│
 │           │◀── {message} ────────────────────────────│
 │◀ toast ───│ runToken expires                         │
```

1. **Gate.** In a read-only session, actions declaring `writes: true` or
   `destructive: true` are not offered (and refused with `ReadOnly`).
2. **Preview.** The host calls `action/preview`. The plugin SHOULD
   compute the change with dry-run writes (`dryRun: true`), which never
   prompt, are never audited, and are allowed in read-only sessions.
3. **Confirmation.** The host displays the plugin name, the action, the
   targets, the plugin's `summary`, and **the diffs computed by Vigie
   during the dry runs**. The plugin's own `diff` is displayed only when
   the preview made no dry run, labelled as provided by the plugin.
   Secret values are always masked there, whatever the plugin may read;
   the ones that change are marked `(changed)`.
   Protected contexts require the stronger confirmation (typing the
   context name); `destructive` actions are highlighted. Actions declaring
   neither `writes` nor `destructive` (e.g. open a URL) are not confirmed.
4. **Run token.** On confirmation the host creates a random, unguessable
   `runToken` bound to the plugin, the action, the targets, the previewed
   writes and the context, and calls `action/run`. The token expires when `action/run`
   returns.
5. **Covered writes.** A write carrying the token is **covered** by the
   user's confirmation — no further prompt — when all of the following
   hold: the target is one of the confirmed targets, **or the request is
   exactly one the preview dry-ran** and whose diff was shown (same method
   and params, `reason`, `dryRun` and `runToken` aside); the action declares
   `writes: true` (a `k8s/delete` additionally needs `destructive: true`);
   and the plugin holds the permission. Any other write — another object,
   another patch of a previewed object, a delete by a non-destructive
   action, no or an expired token — is **confirmed separately**, with
   Vigie's diff of that write. An action writing many objects (a Helm
   rollback) therefore asks once, provided its preview dry-runs every write
   and its run repeats them unchanged.
6. **Audit.** Every applied write (covered or not) is audited like a native
   action, with `source: plugin:<name>`, the action or command ID, the
   `reason`, the target, the diff and the outcome. `unchanged` and
   `dryRun` writes are not audited.
7. **Decline.** A declined write returns `Rejected` to the plugin, which
   SHOULD stop and return an error.

### 13.2 Commands and background writes

`command/run` has no up-front confirmation: its `runToken` covers nothing
and only ties its writes to the command in the audit log, so **every
write is confirmed**. Writes made outside any hook (from a watch handler,
for instance) are confirmed the same way when the UI can show a prompt;
otherwise they fail with `Blocked`, `data.reason: "no-prompt"`.

### 13.3 Guard rails, in order

1. permission (`PermissionDenied`);
2. read-only session, unless `dryRun` (`ReadOnly`);
3. masked Secret value in the payload (`Blocked`, `masked-secret-value`);
4. target validation, preconditions (`InvalidTarget`, `NotFound`, `Conflict`);
5. diff; nothing to change → `unchanged`, no prompt;
6. confirmation unless covered (`Rejected`);
7. the API call with the user's credentials (`Forbidden`, `Conflict`…);
8. audit.

## 14. Limits

Announced in `initialize.limits`; defaults:

| Limit                         | Default        | When exceeded                                    |
|-------------------------------|----------------|--------------------------------------------------|
| message size (both ways)      | 4 MiB          | `MessageTooLarge`; framing over it: fatal         |
| host API rate                 | 50/s, burst 100 (token bucket) | `RateLimited`, `retryAfterMs`     |
| host API concurrency          | 16 in flight   | `RateLimited`                                    |
| `ui/notify` rate              | 1/s, burst 5   | `RateLimited`                                    |
| watches per plugin            | 16             | `LimitExceeded`                                  |
| objects per hook batch        | 500            | (host side)                                      |
| `net/fetch` body (each way), `k8s/proxy` body | 2 MiB | `LimitExceeded`                          |
| `k8s/logs` text               | 1 MiB, 10000 lines | `truncated`                                  |
| `sigstore/verify` bundle / artifact | 1 MiB / 2 MiB | `LimitExceeded`                             |
| memory of a T3 module         | 256 MiB        | allocation fails in the module                   |
| storage value / total         | 64 KiB / 1 MiB | `LimitExceeded`                                  |
| stderr                        | 64 KiB/s, 4 KiB lines | dropped / truncated                       |
| pending notifications         | 1024           | connection closed                                |

## 15. Robustness

- **Crash**: the process exits without `exit`, or the connection fails
  (framing error, broken pipe). In-flight hooks fail; the host shows a
  toast "plugin X stopped" and restarts the plugin on next need with
  exponential backoff (1 s, 2 s, 4 s… capped at 30 s).
- After **3 crashes within 5 minutes** the plugin is **disabled for the
  session**; the plugins screen shows why and offers to re-enable it.
- **Unresponsive plugin**: 5 consecutive hook timeouts during which the
  plugin sent nothing, not even a host API call → the host kills and
  restarts it (counted as a crash).
- **T3 interruption**: before compiling a module, the host adds a check of
  a stop flag at every loop header and at the start of the functions that
  call others (one in 1 000 also yields to the host). A module stuck in a
  loop is thus stopped when the host kills it, without the cost of checking
  at every instruction. A module the host cannot rewrite (an instruction it
  does not know, no exported memory) runs with the runtime's own checks,
  slower but equally stoppable. The module's behaviour is unchanged.
- A plugin that exits with `UnsupportedProtocol` or fails `initialize` is
  not restarted.
- Hook errors and invalid output never break the UI: cells show `?`,
  tabs show the error, actions show an error toast.

## 16. Method table

<!-- methods:begin -->
| Direction | Method | Kind | Permission | Timeout |
|---|---|---|---|---|
| host → plugin | `initialize` | request | — | 5 s |
| host → plugin | `initialized` | notification | — | — |
| host → plugin | `shutdown` | request | — | 2 s |
| host → plugin | `exit` | notification | — | — |
| both | `$/cancelRequest` | notification | — | — |
| host → plugin | `columns/compute` | request | — | 500 ms |
| host → plugin | `details/render` | request | — | 2 s |
| host → plugin | `action/preview` | request | — | 20 s |
| host → plugin | `action/run` | request | — | 60 s + 5 min |
| host → plugin | `command/run` | request | — | 60 s + 5 min |
| host → plugin | `security/check` | request | — | 2 s |
| host → plugin | `security/findings` | request | — | 5 s |
| host → plugin | `problems/detect` | request | — | 5 s |
| host → plugin | `view/rows` | request | — | 2 s |
| host → plugin | `status/render` | request | — | 500 ms |
| host → plugin | `context/changed` | notification | — | — |
| host → plugin | `k8s/changed` | notification | — | — |
| plugin → host | `k8s/list` | request | `k8s:read:<kind>` | 10 s |
| plugin → host | `k8s/get` | request | `k8s:read:<kind>` | 10 s |
| plugin → host | `k8s/watch` | request | `k8s:read:<kind>` | 10 s |
| plugin → host | `k8s/unwatch` | request | — | 2 s |
| plugin → host | `k8s/apply` | request | `k8s:write:<kind>` | 15 s + 5 min |
| plugin → host | `k8s/patch` | request | `k8s:write:<kind>` | 15 s + 5 min |
| plugin → host | `k8s/delete` | request | `k8s:write:<kind>` | 15 s + 5 min |
| plugin → host | `k8s/exec` | request | `k8s:exec` | 60 s + 5 min |
| plugin → host | `k8s/logs` | request | `k8s:logs` | 10 s |
| plugin → host | `k8s/proxy` | request | `k8s:proxy:<kind>:<port>` | 10 s |
| plugin → host | `ui/notify` | request | `ui:notify` | 2 s |
| plugin → host | `ui/confirm` | request | `ui:confirm` | 2 s + 5 min |
| plugin → host | `ui/openURL` | request | `network:<url>` | 2 s |
| plugin → host | `net/fetch` | request | `network:<url>` | 30 s |
| plugin → host | `sigstore/verify` | request | — | 30 s |
| plugin → host | `clipboard/write` | request | `clipboard` | 2 s |
| plugin → host | `storage/get` | request | — | 2 s |
| plugin → host | `storage/set` | request | — | 2 s |
| plugin → host | `storage/delete` | request | — | 2 s |
<!-- methods:end -->

"+ 5 min" is the user-decision allowance of §7.3. `k8s:write:<kind>`
also satisfies `k8s:read:<kind>`.

## 17. Complete session example

Frames shown without their header; `→` host to plugin, `←` plugin to host.

```text
→ {"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"supportedProtocols":[1],
   "vigieVersion":"0.6.0","plugin":{"name":"ops-actions","version":"0.1.0"},
   "grantedPermissions":["k8s:read:pods","k8s:write:deployments.apps","network:https://grafana.example.com/d/","ui:notify"],
   "session":{"context":"prod-eu","namespace":"shop","protected":true},"theme":{"name":"vigie-dark","dark":true},
   "limits":{"maxMessageBytes":4194304,"maxConcurrentRequests":16,"maxWatches":16,
   "hostApi":{"perSecond":50,"burst":100},"notify":{"perSecond":1,"burst":5},"maxBatchObjects":500,
   "storageMaxValueBytes":65536,"storageMaxTotalBytes":1048576}}}
← {"jsonrpc":"2.0","id":1,"result":{"protocol":1,"plugin":{"name":"ops-actions","version":"0.1.0"},
   "capabilities":{"actions":["grafana.open","ops.ack"]}}}
→ {"jsonrpc":"2.0","method":"initialized"}

   (the user presses A on deployment shop/api)
→ {"jsonrpc":"2.0","id":2,"method":"action/preview","params":{"action":"ops.ack","context":"prod-eu",
   "kind":"deployments.apps","targets":[{"kind":"deployments.apps","namespace":"shop","name":"api",
   "uid":"d1","resourceVersion":"5531","object":{"metadata":{"name":"api"}}}],"params":{}}}
← {"jsonrpc":"2.0","id":1,"method":"k8s/patch","params":{"context":"prod-eu","kind":"deployments.apps",
   "namespace":"shop","name":"api","patchType":"merge",
   "patch":{"metadata":{"annotations":{"ops.example.com/acknowledged-by":"jane"}}},"dryRun":true}}
→ {"jsonrpc":"2.0","id":1,"result":{"outcome":"dryRun","diff":" metadata:\n+  annotations:\n+    ops.example.com/acknowledged-by: jane\n"}}
← {"jsonrpc":"2.0","id":2,"result":{"summary":"Annotate api as acknowledged by jane",
   "diff":" metadata:\n+  annotations:\n+    ops.example.com/acknowledged-by: jane\n"}}

   (Vigie shows the confirmation; protected context: the user types "prod-eu")
→ {"jsonrpc":"2.0","id":3,"method":"action/run","params":{"action":"ops.ack","context":"prod-eu",
   "kind":"deployments.apps","targets":[{"kind":"deployments.apps","namespace":"shop","name":"api",
   "uid":"d1","resourceVersion":"5531"}],"params":{},"runToken":"rt_5d0c6b2f8a7e41b3a1c9e2d4f6a8b0c2"}}
← {"jsonrpc":"2.0","id":2,"method":"k8s/patch","params":{"context":"prod-eu","kind":"deployments.apps",
   "namespace":"shop","name":"api","patchType":"merge",
   "patch":{"metadata":{"annotations":{"ops.example.com/acknowledged-by":"jane"}}},
   "reason":"Acknowledge shop/api","runToken":"rt_5d0c6b2f8a7e41b3a1c9e2d4f6a8b0c2"}}
→ {"jsonrpc":"2.0","id":2,"result":{"outcome":"applied","object":{"kind":"deployments.apps",
   "namespace":"shop","name":"api","uid":"d1","resourceVersion":"5532"},"diff":"…"}}
← {"jsonrpc":"2.0","id":3,"method":"ui/notify","params":{"level":"success","message":"Acknowledged api"}}
→ {"jsonrpc":"2.0","id":3,"result":null}
← {"jsonrpc":"2.0","id":3,"result":{"message":"Acknowledged api"}}

   (10 minutes later, idle)
→ {"jsonrpc":"2.0","id":4,"method":"shutdown"}
← {"jsonrpc":"2.0","id":4,"result":null}
→ {"jsonrpc":"2.0","method":"exit"}
```

Ids are per sender: the plugin's request `2` and the host's request `2`
are unrelated.
