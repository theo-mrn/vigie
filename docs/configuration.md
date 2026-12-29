# Configuration

Vigie fonctionne sans configuration. Le fichier `config.yaml` sert à protéger des contextes, régler la couche sécurité, changer les raccourcis et déclarer des plugins T1.

- [Emplacement et outils](#emplacement-et-outils)
- [Règles générales](#règles-générales)
- [`ui`](#ui)
- [`contexts`](#contexts)
- [`cache`](#cache)
- [`logs`](#logs)
- [`debug`](#debug)
- [`security`](#security)
- [`keys`](#keys)
- [`aliases`](#aliases)
- [`plugins`](#plugins)
- [Exemple complet](#exemple-complet)

## Emplacement et outils

Vigie cherche le fichier dans cet ordre :

1. `--config <fichier>` ;
2. si `XDG_CONFIG_HOME` n'est pas défini et que `~/.config/vigie/config.yaml` existe : ce fichier (pratique sous macOS) ;
3. sinon `$XDG_CONFIG_HOME/vigie/config.yaml` : `~/.config/vigie/config.yaml` sous Linux, `~/Library/Application Support/vigie/config.yaml` sous macOS, `%LOCALAPPDATA%\vigie\config.yaml` sous Windows.

```sh
vigie config path                 # chemin résolu (mêmes règles que l'application)
vigie config init                 # écrit un fichier commenté, valeurs par défaut, mode 0600 (dossier 0700)
vigie config init --force         # remplace un fichier existant (sinon : refus)
vigie config validate             # valide le fichier résolu
vigie config validate autre.yaml  # ou un autre fichier ; « - » lit l'entrée standard
vigie config view                 # configuration effective : fichier fusionné avec les défauts
```

`vigie config validate` affiche chaque problème sous la forme `fichier:line L:C: clé: message` et sort avec un code non nul si le fichier est invalide : utilisable en pre-commit ou en CI pour une config d'équipe.

```
$ vigie config validate config.yaml
config.yaml:line 3:3: ui.refreshMs: must be between 10 and 5000, got 1
config.yaml:line 6:7: plugins.commands[0].appliesTo: at least one kind is required ("*" for all kinds)
config.yaml:line 8:14: plugins.commands[0].args[0]: unknown variable .Token (allowed: .Context .Namespace .Name .Kind .Labels .Selection)
vigie: config.yaml: 3 problem(s) found
```

## Règles générales

- **Validation stricte** : une clé inconnue est une erreur (une faute de frappe ne passe pas inaperçue), tout comme une valeur hors bornes. Toutes les erreurs sont rapportées en une fois, avec ligne, colonne et chemin de la clé.
- **Valeurs absentes = défauts** : un fichier peut ne contenir que ce qui change.
- **Rechargement à chaud** : le fichier est surveillé. Une nouvelle version valide s'applique immédiatement (politiques des contextes comprises) ; une version invalide est refusée, l'ancienne reste en vigueur et l'erreur est écrite dans le journal interne.
- **Durées** au format Go : `90s`, `5m`, `1h30m`, `24h`.
- Taille maximale du fichier : 1 Mio.

## `ui`

| Clé | Défaut | Valeurs |
|---|---|---|
| `ui.theme` | `dark` | `dark`, `light`, `high-contrast`, ou le chemin d'un fichier de thème. Un chemin relatif est résolu par rapport au dossier du fichier de config, `~/` par rapport au dossier personnel ; le fichier doit exister. |
| `ui.icons` | `auto` | `auto` (Unicode ; Nerd Font si `VIGIE_NERD_FONT=1` ; ASCII si la locale n'est pas UTF-8), `nerd`, `ascii`. `--no-icons` force `ascii`. |
| `ui.refreshMs` | `100` | 10 à 5000. Délai minimal entre deux rafraîchissements d'une liste déclenchés par le cluster (coalescence des mises à jour). |
| `ui.wide` | `false` | Affiche les colonnes « wide » au démarrage (`w` bascule). |
| `ui.pinnedContexts` | `[]` | 5 contextes au plus, surveillés en direct, avec une alerte quand l'un passe au rouge ([guide](user-guide.md#watchdog)). |

## `contexts`

Politique attachée aux contextes du kubeconfig. Chaque clé est un **nom exact** de contexte ou un **motif glob**.

| Clé | Défaut | Effet |
|---|---|---|
| `contexts.<nom>.protected` | non défini (faux) | Contexte protégé : en-tête rouge et badge `PROD`, confirmation en **retapant le nom** de la ressource, **aucune action destructrice en lot**. |
| `contexts.<nom>.readonly` | non défini (faux) | Aucune action d'écriture sur ce contexte (badge `READ-ONLY`). |
| `contexts.<nom>.labels` | `{}` | Labels libres. `env: prod` ou `env: production` (insensible à la casse) rend le contexte **protégé**, quoi que dise `protected`. |
| `contexts.<nom>.portForwardProfiles` | `{}` | Groupes de port-forwards à lancer ensemble (ci-dessous). |

**Motifs glob** : `*` (n'importe quelle suite de caractères, **y compris `/`**, pour les ARN EKS du type `arn:aws:eks:eu-west-1:123456789012:cluster/prod`), `?` (un caractère), `[abc]`, `[a-z]` ; `\` échappe un caractère spécial. Mettez les motifs entre guillemets en YAML.

**Plusieurs entrées peuvent s'appliquer** à un même contexte :

1. tous les motifs qui correspondent s'appliquent, du **moins spécifique au plus spécifique** (motif le plus court d'abord ; à longueur égale, ordre alphabétique) ;
2. puis l'entrée au **nom exact**, qui l'emporte sur tous les motifs ;
3. chaque entrée surcharge les précédentes clé par clé : les `labels` sont fusionnés, et un `protected` ou `readonly` **explicite** (`true` comme `false`) remplace la valeur héritée ; une clé absente ne change rien.

```yaml
contexts:
  "*":                       # tous les contextes…
    readonly: true           # …en lecture seule par défaut
  "kind-*":
    readonly: false          # sauf les clusters kind locaux
    labels: { env: dev }
  "arn:aws:eks:*:cluster/prod-*":
    labels: { env: prod }    # protégés (env=prod)
  prod-eu-break-glass:
    readonly: false          # nom exact : l'emporte sur "*"
    protected: true
```

`--readonly` en ligne de commande s'ajoute à tout cela : il rend **tous** les contextes en lecture seule, sans exception.

### Profils de port-forward

```yaml
contexts:
  "kind-*":
    portForwardProfiles:
      dev-stack:             # minuscules, chiffres, « - »
        - { namespace: payments, name: api, localPort: 8080, remotePort: http }
        - { namespace: payments, kind: pod, name: db-0, localPort: 5432, remotePort: 5432 }
```

`kind` vaut `service` (défaut) ou `pod`. `remotePort` accepte un numéro ou un nom de port. Un même `localPort` ne peut pas servir deux fois dans un profil. Le profil se lance et s'arrête depuis la palette.

## `kubeconfig`

Les kubeconfigs lus en plus du principal (`$KUBECONFIG` ou `~/.kube/config`). Lu au démarrage.

| Clé | Défaut | Valeurs |
|---|---|---|
| `kubeconfig.discover` | `true` | `false` : seulement le kubeconfig principal. |
| `kubeconfig.paths` | `[]` | Motifs glob (`~/` = dossier personnel). Vide : `~/.kube/*config`, `*.yaml`, `*.yml`, `*.kubeconfig`, `~/.kube/configs/*`, `~/.kube/config.d/*`. Une liste non vide remplace ces motifs et s'applique même quand `$KUBECONFIG` est défini. |

Chaque fichier trouvé reste isolé : ses contextes n'empruntent jamais l'utilisateur ou le cluster d'un autre fichier. Un contexte dont le nom est déjà pris est listé `<nom>@<fichier>`. Sans `kubeconfig.paths`, un `$KUBECONFIG` défini désactive la découverte (comme kubectl, il désigne les fichiers à lire).

```yaml
kubeconfig:
  paths: [ "~/clusters/*.yaml", "~/.kube/config.d/*" ]
```

## `cache`

| Clé | Défaut | Effet |
|---|---|---|
| `cache.idleTTL` | `5m` | Arrête de surveiller (watch) un type de ressource inutilisé depuis ce délai. Pods, events et namespaces restent surveillés. |
| `cache.sessionIdleTTL` | `30m` | Ferme la session d'un contexte inutilisé depuis ce délai (après un changement de contexte). |

Les deux doivent être positifs ou nuls.

## `logs`

| Clé | Défaut | Effet |
|---|---|---|
| `logs.bufferLines` | `10000` | Lignes gardées par vue de logs (1 à 1 000 000). Au-delà, les plus anciennes sont oubliées. |

## `debug`

Images et options des actions « Debug container » et « Debug node ».

| Clé | Défaut | Effet |
|---|---|---|
| `debug.defaultImage` | `nicolaka/netshoot:latest` | Image du conteneur éphémère. |
| `debug.nodeImage` | `""` | Image du pod de debug d'un nœud ; vide = `defaultImage`. |
| `debug.targetProfile` | `general` | Droits du conteneur : `general`, `baseline`, `restricted`, `netadmin`, `sysadmin`, `legacy` (comme `kubectl debug --profile`). |
| `debug.nodeNamespace` | `default` | Namespace où sont créés les pods de debug des nœuds. |

En équipe, préférez une image de votre registry, épinglée à une version. L'aperçu avertit si l'image sort de `security.allowedRegistries`.

## `security`

| Clé | Défaut | Effet |
|---|---|---|
| `security.allowedRegistries` | `[]` | Préfixes d'images autorisés (`ghcr.io/myorg`, `registry.internal`, `docker.io/library`). Vide = règle `VIG-IMG-003` désactivée. |
| `security.excludeNamespaces` | `[]` | Namespaces ignorés par les règles de posture (par exemple `kube-system`). |
| `security.disabledRules` | `[]` | Identifiants de règles à désactiver (`VIG-POD-009`). Liste des règles : [guide utilisateur](user-guide.md#vues-sécurité). |
| `security.customRules` | `[]` | Règles de posture en CEL (ci-dessous). |
| `security.ruleFiles` | `[]` | Fichiers, dossiers ou motifs glob contenant des règles CEL. |
| `security.trivy.enabled` | `auto` | `auto` : utilise `trivy` s'il est dans le `PATH` ; `true` ; `false` : jamais de scan local. Les rapports d'un Trivy Operator sont lus dans tous les cas. |
| `security.trivy.cacheTTL` | `24h` | Durée de vie des résultats de scan, en cache par digest d'image. |

Le scan local n'est jamais automatique : il part à la demande (`i` dans l'onglet Security).

### Règles de posture en CEL

```yaml
security:
  customRules:
    - id: TEAM-001
      title: Deployments must carry an owner label
      severity: medium              # info | low | medium | high | critical
      kinds: [deployments]
      expression: 'has(object.metadata.labels) && has(object.metadata.labels.owner)'
      message: Add metadata.labels.owner to identify the owning team.
      fix: |
        metadata:
          labels:
            owner: team-platform
  ruleFiles: [ "rules/*.yaml" ]
```

Comme dans une ValidatingAdmissionPolicy, l'expression décrit ce qui est **correct** : `true` passe, `false` produit un finding. L'objet est dans `object`. Les expressions de `customRules` et les fichiers de `ruleFiles` sont vérifiés par `vigie config validate`.

Un fichier de `ruleFiles` contient une liste de règles, ou une clé `rules:` avec cette liste. Un chemin relatif est résolu par rapport au dossier du fichier de config.

Ces règles tournent dans l'interface et dans `vigie security`.

## `keys`

Associe un nom de raccourci, un identifiant d'action ou un verbe d'action à une liste de touches.

```yaml
keys:
  palette: ["ctrl+p", "ctrl+k"]   # raccourci de l'interface (nom : voir le guide)
  delete: ["ctrl+d"]              # verbe : toutes les actions « *.delete »
  workload.scale: ["+"]           # identifiant d'action précis
  wide: []                        # liste vide : désactive le raccourci
```

- Noms des raccourcis de l'interface et valeurs par défaut : [guide utilisateur](user-guide.md#raccourcis-clavier).
- Identifiants des actions intégrées : `resource.delete`, `pod.delete-force`, `resource.edit`, `pod.shell`, `pod.port-forward`, `pod.debug`, `pod.cp`, `workload.scale`, `workload.restart`, `workload.rollback`, `workload.pause`, `workload.resume`, `node.cordon`, `node.uncordon`, `node.drain`, `node.debug`, `cronjob.trigger`, `resource.incident-bundle`, `resource.copy-name`, `resource.copy-yaml`, `secret.copy-value` ; plugins T1 : `cmd.<id>`.
- Un nom qui n'est pas un raccourci de l'interface est traité comme un identifiant ou un verbe d'action : l'identifiant exact l'emporte sur le verbe, qui l'emporte sur la touche par défaut de l'action.
- Syntaxe des touches : `a`, `A`, `ctrl+x`, `shift+tab`, `enter`, `esc`, `space`, `up`, `pgdown`, `home`…
- `Ctrl+C` quitte toujours, même si vous redéfinissez `quit`.

## `aliases`

Raccourcis de palette vers un type de ressource (nom, nom complet ou alias existant) :

```yaml
aliases:
  dp: deployments
  vs: virtualservices.networking.istio.io
```

Un alias ne peut pas contenir d'espace ; sa cible ne peut pas être vide. Utilisation : `:dp` dans la palette.

## `plugins`

| Clé | Défaut | Effet |
|---|---|---|
| `plugins.requireSigned` | `false` | `true` : refuse les plugins T2/T3 non signés (cosign). Sans effet sur les plugins T1, qui sont des commandes que vous déclarez vous-même. |
| `plugins.disabled` | `[]` | Plugins installés à ne pas charger. |
| `plugins.settings` | `{}` | Réglages des plugins installés, par nom de plugin (ci-dessous). |
| `plugins.index` | — | Index de l'équipe pour `vigie plugin search` : URL `https://` ou fichier (chemin relatif au `config.yaml`). [Format](plugins.md#chercher-un-plugin). |
| `plugins.commands` | `[]` | Plugins T1 (ci-dessous). |

### Réglages des plugins (`plugins.settings`)

Chaque plugin installé reçoit la partie qui porte son nom. Vigie la transmet telle quelle : les clés, leurs valeurs par défaut et leur vérification sont décrites dans le README du plugin.

```yaml
plugins:
  settings:
    cost:
      currency: EUR
      cpuHour: 0.0316
      memoryGiBHour: 0.0042
```

Un changement est pris en compte sans redémarrer Vigie : seuls les plugins dont les réglages ont changé sont relancés. Un réglage ne donne aucun droit : une URL écrite ici doit toujours être couverte par une permission accordée au plugin. N'y mettez pas de mot de passe : le fichier est lu en clair.

### Plugins T1 (`plugins.commands`)

Un plugin T1 ajoute une action (palette + raccourci) qui lance une commande externe sur la sélection.

```yaml
plugins:
  commands:
    - id: stern                      # requis, unique : minuscules, chiffres, « - », « . »
      title: "Logs avec stern"       # défaut : l'id
      appliesTo: [pods, deployments] # requis : types (nom, alias) ou "*" pour tous
      key: "L"                       # optionnel
      command: stern                 # requis : exécutable (cherché dans le PATH ; « ~/ » accepté)
      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
      mode: foreground               # foreground (défaut) | background | output
      confirm: false                 # true : confirmation + audit
      destructive: false             # true : traité comme une action destructrice (confirmation renforcée, audit)
```

| Champ | Défaut | Description |
|---|---|---|
| `id` | — (requis) | Identifiant stable ; l'action s'appelle `cmd.<id>` (utilisable dans `keys`). Source dans l'audit : `plugin:<id>`. |
| `title` | l'`id` | Libellé dans la palette et la barre d'aide. |
| `appliesTo` | — (requis) | Types de ressources concernés ; `"*"` pour tous. |
| `key` | aucune | Touche de l'action. |
| `command` | — (requis) | Programme à lancer. |
| `args` | `[]` | Arguments, chacun est un template Go. |
| `mode` | `foreground` | `foreground` : suspend l'interface et donne le terminal à la commande (pour `stern`, `k9s`, `less`…). `background` : lancée détachée, sans entrée ni sortie. `output` : sortie (stdout + stderr) affichée dans un panneau, avec un délai maximal de 30 s et 1 Mio de sortie. |
| `confirm` | `false` | La commande est traitée comme une écriture : confirmation (aperçu de la ligne de commande exacte ; sur un contexte protégé, en retapant le nom), inscription dans l'audit, et refus en lecture seule. |
| `destructive` | `false` | Comme `confirm`, et en plus : marquée destructrice dans l'aperçu, et refusée sur une sélection multiple dans un contexte protégé. |

**Variables des templates** (et seulement elles ; toute autre est une erreur de validation) :

| Variable | Contenu |
|---|---|
| `{{.Context}}` | contexte du kubeconfig |
| `{{.Namespace}}` | namespace du premier objet sélectionné |
| `{{.Name}}` | nom du premier objet sélectionné |
| `{{.Kind}}` | type, en minuscules (`pod`, `deployment`) |
| `{{.Labels}}` | labels du premier objet (`{{index .Labels "app"}}`) |
| `{{.Selection}}` | tous les objets marqués : `{{range .Selection}}{{.Namespace}}/{{.Name}} {{end}}` |

**Sécurité des plugins T1** :

- Les arguments sont rendus un par un et passés **en tableau** à `exec` : jamais de shell. Un nom de ressource hostile (`; rm -rf ~`) reste un argument inerte.
- **Environnement** : la commande hérite de l'environnement de Vigie **moins** `KUBECONFIG`, `KUBERNETES_SERVICE_HOST` et `KUBERNETES_SERVICE_PORT` (ces deux derniers permettraient à une bibliothèque cliente de prendre le ServiceAccount du pod quand Vigie tourne dans un cluster). Conséquence : les outils comme `stern` ou `kubectl` lisent `~/.kube/config` ; passez-leur `--context {{.Context}}`. Si Vigie tourne sur un autre kubeconfig, transmettez-le explicitement :

  ```yaml
  command: env
  args: ["KUBECONFIG=/chemin/vers/kubeconfig", "stern", "-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
  ```

  Même chose pour un contexte venu d'un kubeconfig découvert (`kind-wl` dans `~/.kube/wl-config`) : un outil externe ne le trouve que dans ce fichier. Et `{{.Context}}` donne le nom affiché par Vigie : pour un nom renommé `<nom>@<fichier>`, l'outil attend `<nom>`.

- Ce filtrage **n'est pas une isolation** : la commande tourne avec vos droits et peut lire tout ce que vous pouvez lire, `~/.kube/config` compris. Ne déclarez que des commandes en lesquelles vous avez confiance (voir le [modèle de sécurité](security-model.md#plugins--ce-que-vigie-garantit-et-ce-quil-ne-garantit-pas)).
- L'aperçu de confirmation montre la ligne de commande exacte qui sera exécutée.

## Exemple complet

```yaml
ui:
  theme: dark
  icons: auto
  refreshMs: 100
  wide: false

contexts:
  "kind-*":
    labels: { env: dev }
  "staging-*":
    readonly: true
  "arn:aws:eks:*:cluster/prod-*":
    labels: { env: prod }

cache:
  idleTTL: 5m
  sessionIdleTTL: 30m

logs:
  bufferLines: 10000

security:
  allowedRegistries: ["ghcr.io/myorg", "registry.internal"]
  excludeNamespaces: [kube-system]
  disabledRules: [VIG-POD-009]
  trivy:
    enabled: auto
    cacheTTL: 24h

keys:
  delete: ["d"]

aliases:
  dp: deployments

plugins:
  requireSigned: false
  disabled: []
  commands:
    - id: stern
      title: "Logs avec stern"
      appliesTo: [pods, deployments]
      key: "L"
      command: stern
      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
    - id: events
      title: "Events (kubectl)"
      appliesTo: ["*"]
      command: kubectl
      args: ["--context", "{{.Context}}", "-n", "{{.Namespace}}", "events", "--for", "{{.Kind}}/{{.Name}}"]
      mode: output
```
