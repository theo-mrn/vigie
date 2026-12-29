package config

// exampleConfig documents every setting (ARCHITECTURE.md §8). Its active
// values are the defaults: loading it yields Default().
const exampleConfig = `# Vigie configuration (` + "`vigie config init`" + `).
# Location: $XDG_CONFIG_HOME/vigie/config.yaml. Changes are applied live.
# Unknown keys are errors, so typos are reported (with their line).

ui:
  theme: dark            # dark | light | high-contrast | path of a theme file
  icons: auto            # auto | nerd | ascii
  refreshMs: 100         # UI refresh coalescing, 10–5000 ms
  wide: false            # show extra columns by default
  metricsInterval: 15s   # metrics-server poll period while CPU/MEM are shown, 5s–5m
  pinnedContexts: []     # up to 5 contexts watched live: an alert when one turns critical
#  pinnedContexts: [ staging, prod-eu, prod-us ]

# Per-context policy. Keys are exact context names or glob patterns
# ("*" also matches "/", e.g. EKS ARNs). Every matching pattern applies,
# the most specific last; an exact name wins over all patterns.
# A context labelled env=prod (or env=production) is always protected:
# red header, retype the resource name to confirm, no destructive bulk actions.
contexts: {}
#  prod-eu:
#    protected: true
#    readonly: false
#    labels: { env: prod }
#  "kind-*":
#    labels: { env: dev }
#    portForwardProfiles:
#      dev-stack:
#        - { namespace: payments, kind: service, name: api, localPort: 8080, remotePort: http }
#        - { namespace: payments, kind: service, name: db, localPort: 5432, remotePort: 5432 }

# Kubeconfig files besides the main one ($KUBECONFIG or ~/.kube/config).
# Each file found is kept apart; a context whose name is already taken is
# listed as "<name>@<file>". Read at startup.
kubeconfig:
  discover: true         # false = only the main kubeconfig
  paths: []              # globs; empty = ~/.kube/*config, *.yaml, *.yml, *.kubeconfig, configs/*, config.d/*
#  paths: [ "~/clusters/*.yaml" ]

cache:
  idleTTL: 5m            # stop watching a resource type unused for this long
  sessionIdleTTL: 30m    # close a cluster session unused for this long

logs:
  bufferLines: 10000     # lines kept per log view

debug:
  defaultImage: nicolaka/netshoot:latest # image for pod.debug ephemeral containers
  nodeImage: ""          # image for node.debug pods (empty = defaultImage)
  targetProfile: general # general | baseline | restricted | netadmin | sysadmin | legacy
  nodeNamespace: default # namespace where node.debug pods are created

security:
  allowedRegistries: []  # e.g. [ "ghcr.io/myorg", "registry.internal" ]
  excludeNamespaces: []  # e.g. [ kube-system ] — skipped by posture rules
  disabledRules: []      # e.g. [ VIG-POD-009 ]
  customRules: []        # CEL rules (true passes, false produces a finding)
#    - id: TEAM-001
#      title: Deployments must carry an owner label
#      severity: medium  # info | low | medium | high | critical
#      kinds: [deployments]
#      expression: 'has(object.metadata.labels) && has(object.metadata.labels.owner)'
#      message: Add metadata.labels.owner to identify the owning team.
#      fix: |
#        metadata:
#          labels:
#            owner: team-platform
  ruleFiles: []          # e.g. [ "~/.config/vigie/rules/*.yaml" ]
  trivy:
    enabled: auto        # auto (if trivy is in PATH) | true | false
    cacheTTL: 24h

# Key bindings: action name -> keys.
keys: {}
#  delete: ["d"]

# Palette aliases: alias -> kind.
aliases: {}
#  dp: deployments

plugins:
  requireSigned: false   # true = refuse unsigned T2/T3 plugins
  disabled: []           # installed plugins that must not be loaded
  index: ""              # team index for "vigie plugin search": https:// URL or file
  # Settings of installed plugins, by name: see the README of each plugin.
  settings: {}
#    cost:
#      currency: EUR
#      cpuHour: 0.0316
#      memoryGiBHour: 0.0042
  # T1 command plugins. Arguments are templates passed as an array, never
  # through a shell. Variables: .Context .Namespace .Name .Kind .Labels
  # .Selection (multi-selection). Audited when confirm or destructive is true.
  commands: []
#    - id: stern
#      title: "Logs with stern"
#      appliesTo: [pods, deployments]
#      key: "L"
#      command: stern
#      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
#      mode: foreground   # foreground (suspends the UI) | background | output (panel)
#      confirm: false
#      destructive: false
`

// Example returns a commented config file whose active values are the
// defaults, with the optional sections shown as comments.
func Example() string { return exampleConfig }
