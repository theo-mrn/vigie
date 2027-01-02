# Vigie — Architecture & choix de conception

> **Vigie** : le poste d'observation en haut du mât, d'où l'on voit venir les problèmes avant tout le monde.
>
> Un client Kubernetes en terminal, moderne et rapide, pensé **sécurité d'abord**. On garde la vitesse de k9s, avec une UX actuelle (palette de commandes, panneaux, souris, thèmes) et une couche DevSecOps intégrée.

Binaire : `vigie` · Module Go : `github.com/<owner>/vigie` · Licence : Apache-2.0

---

## 0. À lire en premier

Ce document est la **source de vérité** du projet. Avant de coder :

1. Lis les sections 1 à 4 en entier : vision, principes, choix techniques, architecture.
2. Travaille **phase par phase** (section 13). Ne commence pas une phase avant que la précédente compile, passe les tests et soit utilisable.
3. Respecte la **règle des couches** (section 4.2) et les **points d'extension** (section 9.11). Ils ne se négocient pas : même avant les plugins, toute action, colonne, règle ou vue passe par un registre.
4. Si une décision de ce document te paraît mauvaise une fois dans le code, **arrête-toi et propose un amendement** au lieu de dévier sans le dire. Note les décisions prises dans `docs/adr/` (un ADR court par décision).
5. Épingle les dernières versions **stables** des dépendances au moment de l'implémentation, et vérifie leur API réelle (notamment Bubble Tea : v2 si elle est stable, sinon v1).

---

## 1. Vision

### 1.1 Le problème
k9s est puissant mais :
- son UX date : commandes `:xxx` à mémoriser, un seul panneau à la fois, peu de feedback visuel, souris quasi inutilisable ;
- il est difficile à découvrir : on ne sait pas ce qui est possible sans lire la doc ;
- il consomme beaucoup de mémoire sur les gros clusters ;
- il ne dit presque rien sur la **sécurité** : RBAC, images vulnérables, pods privilégiés, politiques.

### 1.2 La proposition de valeur
1. **Rapide et fiable** : tout est servi depuis un cache local alimenté par des watch. Aucune action de navigation n'attend le réseau.
2. **Découvrable** : une palette `Ctrl+K` floue donne accès à tout, et l'aide contextuelle est toujours visible.
3. **Multi-panneaux** : liste, YAML, logs et events côte à côte.
4. **Sécurité intégrée** (le vrai différenciateur) :
   - « qui peut faire quoi » (analyse RBAC) ;
   - posture des workloads (Pod Security Standards, privilèges, hostPath, capabilities…) ;
   - vulnérabilités des images (via Trivy) ;
   - secrets masqués par défaut, mode lecture seule, garde-fous sur les clusters de prod.
5. **Sûr par défaut** : aucune action destructrice sans confirmation explicite, et un journal local de toutes les actions d'écriture.

### 1.3 Non-objectifs (v1)
- Pas de GUI desktop ni web. L'architecture doit **permettre** d'en ajouter une plus tard, mais on n'en écrit pas.
- Pas de remplacement de `kubectl apply`/GitOps : Vigie sert à observer, diagnostiquer et intervenir ponctuellement.
- Pas de stockage de métriques historiques : on lit `metrics-server` (et les stats du kubelet pour le disque) en direct, pas de TSDB. Un historique en mémoire depuis le lancement alimente la vue « Cluster » ; rien n'est écrit sur disque (ADR 0010).
- Pas de gestion de clusters (création, upgrade).

---

## 2. Principes UX

| Principe | Concrètement |
|---|---|
| **Zéro attente** | Navigation depuis le cache. Les appels réseau (logs, exec, describe) sont asynchrones avec un indicateur, et l'UI ne gèle jamais. |
| **Tout est dans la palette** | Chaque action, vue, namespace ou contexte est une entrée de la palette `Ctrl+K`. Les raccourcis clavier ne sont que des accélérateurs. |
| **Aide toujours visible** | Barre du bas contextuelle avec les 5 à 7 actions pertinentes pour la sélection courante. `?` affiche l'aide complète. |
| **Clavier d'abord, souris bienvenue** | Navigation vim et flèches. Clic pour sélectionner, scroll, drag pour redimensionner les panneaux. |
| **Couleur = sens** | Vert OK, jaune transitoire, rouge problème, gris terminé. Jamais la couleur seule : toujours un texte ou une icône en plus (accessibilité). |
| **Le contexte se voit** | Le contexte et le namespace sont toujours affichés dans l'en-tête. Un contexte marqué `prod` change la couleur de l'en-tête (bandeau rouge). |
| **Pas de surprise** | Toute écriture affiche ce qui va se passer (diff ou résumé) et demande confirmation. En prod, on doit retaper le nom de la ressource. |
| **Dégradation propre** | Pas de RBAC sur une ressource : la vue l'indique clairement, pas de crash. Terminal sans truecolor : palette 256 couleurs. Pas de Nerd Font : symboles ASCII. |

### 2.1 Layout cible

```
┌─ vigie ⎈ ─ ctx: prod-eu ▸ cluster: eks-prod ▸ ns: payments ───────── ⚠ PROD ─┐
│ ┌ Pods (42) ─ filtre: api ─────────────┐ ┌ Détails ─ YAML │ Events │ Logs ──┐ │
│ │ NAME            READY STATUS    AGE  │ │                                   │ │
│ │›api-7f9c-x2     2/2   Running   3d   │ │  (panneau contextuel de la        │ │
│ │ api-7f9c-k8     1/2   CrashLoop 3d   │ │   ressource sélectionnée)         │ │
│ │ worker-55-ab    1/1   Running   1h   │ │                                   │ │
│ └──────────────────────────────────────┘ └───────────────────────────────────┘ │
│ 🛡 2 findings: privileged container · image CVE-critical (3)                    │
├────────────────────────────────────────────────────────────────────────────────┤
│ ⏎ détails  l logs  s shell  e edit  d delete  / filtre  ^K palette  ? aide      │
└────────────────────────────────────────────────────────────────────────────────┘
```

- Panneau gauche : liste de la ressource courante.
- Panneau droit (repliable avec `Tab`/`z`) : onglets YAML / Describe / Events / Logs / Sécurité de la sélection.
- Ligne sécurité : résumé des findings de la sélection (ou du namespace).
- Plein écran sur n'importe quel panneau : `f`.

---

## 3. Choix techniques

### 3.1 Terminal (TUI) plutôt qu'une app desktop
- La cible (devs, SRE, DevSecOps) vit dans le terminal : SSH, bastions, tmux, enchaînement avec `kubectl`.
- Le créneau GUI est saturé (Lens, Freelens, Headlamp, Aptakube, Seabird).
- Les terminaux modernes suffisent pour l'UX visée : truecolor, souris, Unicode, graphiques en braille ou en blocs, protocole graphique kitty en option.
- **Garde-fou** : le moteur (section 5) ne dépend d'aucune bibliothèque UI. Une GUI (Wails) ou une UI web pourra le réutiliser.

### 3.2 Go plutôt que Rust
Rust (Ratatui + kube-rs) a été sérieusement envisagé. On choisit Go parce que :
- **`client-go` est l'implémentation de référence** : informers, exec/port-forward, plugins d'authentification (exec, OIDC, EKS/GKE/AKS), cas limites de kubeconfig ;
- **l'écosystème sécurité est en Go** : Trivy, Kyverno, OPA, le SDK Helm, les printers de `kubectl`. On peut les **importer comme bibliothèques** au lieu d'appeler leur CLI ;
- on arrive plus vite à un premier résultat utilisable.

Coût accepté : un peu plus de mémoire qu'en Rust. On le compense par la discipline du cache (section 5.3).

### 3.3 Stack

| Besoin | Choix | Notes |
|---|---|---|
| Framework TUI | **Bubble Tea** (Charm) | Architecture Elm : Model → Update → View |
| Composants | **Bubbles** (textinput, viewport, spinner, key, help) | La liste principale est un composant **maison** (voir section 6.4) |
| Styles / layout | **Lip Gloss** | Couleurs adaptatives clair/sombre |
| Fuzzy matching | `github.com/sahilm/fuzzy` | Palette et filtres |
| Kubernetes | `k8s.io/client-go`, `api`, `apimachinery` | Clientset typé, client dynamique, discovery |
| Métriques | `k8s.io/metrics` | Optionnel, si metrics-server est présent |
| Coloration YAML | `github.com/alecthomas/chroma/v2` | |
| Config | YAML + `gopkg.in/yaml.v3`, chemins XDG via `github.com/adrg/xdg` | |
| CLI | `github.com/spf13/cobra` | Flags compatibles kubectl : `--context`, `-n`, `-A`, `--kubeconfig` |
| Logs internes | `log/slog` vers un fichier | **Jamais sur stdout/stderr** : ça corromprait l'écran |
| Scan d'images | Trivy (CLI détectée au runtime en v1, bibliothèque à évaluer ensuite) | Voir section 7.3 |
| Plugins | JSON-RPC 2.0 sur stdio (implémentation maison légère ou `github.com/sourcegraph/jsonrpc2`) ; `github.com/tetratelabs/wazero` (WASM) ; plus tard `go.starlark.net` | Voir section 9 |
| Tests TUI | `github.com/charmbracelet/x/exp/teatest` | Golden files |
| Tests K8s | `client-go/kubernetes/fake`, `envtest`, `kind` pour l'e2e | |
| Lint | `golangci-lint` (config stricte), `govulncheck` | |
| Release | GoReleaser, signature cosign, SBOM (syft), Homebrew tap | Supply chain propre : c'est un outil sécurité |

---

## 4. Architecture

### 4.1 Vue d'ensemble

```
                 ┌───────────────────────────────────────────┐
                 │                 cmd/vigie                  │  CLI, flags, wiring
                 └───────────────┬───────────────────────────┘
                                 │
        ┌────────────────────────▼─────────────────────────┐
        │                    internal/tui                   │  Bubble Tea
        │  app · layout · views · components · palette · keys│  (dépend du moteur,
        └────────────────────────┬─────────────────────────┘   jamais l'inverse)
                                 │  API publique du moteur (Go interfaces)
        ┌────────────────────────▼─────────────────────────┐
        │                     internal/core                  │  Moteur UI-agnostique
        │                                                    │
        │  cluster/   connexion, contextes, multi-cluster    │
        │  cache/     informers, store, transform, events    │
        │  resource/  registre des types (natifs + CRD)      │
        │  render/    objet K8s → Row / Details (pur)        │
        │  action/    delete, scale, restart, exec, pf, edit │
        │  logs/      streaming multi-pods                   │
        │  security/  rbac, posture, images, policies        │
        │  audit/     journal local des écritures            │
        │  config/    config utilisateur, thèmes, keymap     │
        └────────────────────────┬─────────────────────────┘
                                 │
                       client-go / API server
```

### 4.2 Règle des couches (non négociable)

- `internal/core/...` **n'importe jamais** `bubbletea`, `lipgloss`, `bubbles` ni quoi que ce soit dans `internal/tui`.
- `internal/tui` ne manipule **jamais** de `*corev1.Pod` ni d'objet API brut. Il consomme des types du moteur (`render.Row`, `render.Details`, `security.Finding`…).
- Tout accès réseau passe par `core`. La TUI n'a pas de clientset.
- Une règle `depguard` dans `golangci-lint` vérifie cette séparation en CI.

### 4.3 Arborescence

```
vigie/
├── cmd/vigie/main.go
├── internal/
│   ├── core/
│   │   ├── cluster/      # Manager, Session (1 par contexte), kubeconfig
│   │   ├── cache/        # Store, informers dynamiques, transforms, bus d'événements
│   │   ├── resource/     # Registry, Kind, discovery, CRD
│   │   ├── render/       # Renderers par kind : columns, row, details, health
│   │   ├── action/       # Action interface + implémentations
│   │   ├── logs/         # Streams, agrégation, ring buffer
│   │   ├── security/
│   │   │   ├── rbac/     # who-can, can-i, matrice
│   │   │   ├── posture/  # règles PSS & bonnes pratiques
│   │   │   ├── images/   # intégration Trivy, cache des résultats
│   │   │   └── finding.go
│   │   ├── audit/
│   │   ├── config/
│   │   └── plugin/       # Manager, rpc/, host/ (API hôte + permissions), wasm/
│   └── tui/
│       ├── app.go        # Root model, routing des messages
│       ├── layout/       # Panneaux, splits, focus, redimensionnement
│       ├── views/        # ListView, DetailView, LogsView, SecurityView, HelpView
│       ├── components/   # Table, StatusBar, Header, Confirm, Toast, Palette
│       ├── keys/         # Keymap (configurable)
│       └── theme/        # Thèmes, styles, fallback 256 couleurs / ASCII
├── pkg/
│   └── sdk/              # SDK public pour écrire des plugins (seul package public)
├── examples/plugins/     # Plugins d'exemple
├── docs/
│   ├── adr/
│   ├── plugin-protocol.md
│   ├── plugin-manifest.schema.json
│   └── ARCHITECTURE.md   # ce fichier
├── testdata/             # Fixtures YAML, golden files
├── .golangci.yml
├── .goreleaser.yml
├── Makefile
└── README.md
```

---

## 5. Le moteur (`internal/core`)

### 5.1 Cluster & sessions

```go
// Session = une connexion vivante à un contexte kubeconfig.
type Session struct {
    Context   string
    Cluster   string
    Namespace string            // namespace par défaut du contexte
    Labels    map[string]string // ex. env=prod (depuis la config Vigie)
    // interne : rest.Config, clientset, dynamic client, discovery, cache
}

type Manager interface {
    Contexts() ([]ContextInfo, error)
    Open(ctx context.Context, name string) (*Session, error)
    Close(name string)
    Active() *Session
}
```

- Plusieurs sessions peuvent être ouvertes (multi-cluster). En v1, une seule est **active** dans l'UI, mais la bascule est instantanée car le cache reste chaud.
- Les sessions inactives sont fermées après N minutes (configurable) pour libérer mémoire et watch.
- `rest.Config` : `UserAgent = "vigie/<version>"`, QPS/Burst raisonnables (50/100).

### 5.2 Registre de ressources

Tout type affichable (natif ou CRD) passe par un registre unique, alimenté au démarrage par la **discovery API**.

```go
type Kind struct {
    GVR        schema.GroupVersionResource
    GVK        schema.GroupVersionKind
    Namespaced bool
    Aliases    []string // "po", "deploy", "svc"…
    Verbs      []string // depuis la discovery : list, watch, delete…
}

type Registry interface {
    All() []Kind
    Lookup(aliasOrName string) (Kind, bool)
    Refresh(ctx context.Context) error // nouvelles CRD
}
```

- Les types natifs ont un **renderer dédié** (colonnes riches). Les CRD utilisent un renderer générique qui lit les `additionalPrinterColumns` de la CRD : on obtient les mêmes colonnes que `kubectl get`.
- La palette ne propose que les kinds pour lesquels l'utilisateur a `list`, vérifié via `SelfSubjectRulesReview`/`SelfSubjectAccessReview` et mis en cache.

### 5.3 Cache

- Basé sur des **informers démarrés à la demande** : on ne watch un type que lorsqu'une vue en a besoin, puis on l'arrête après inactivité (TTL configurable, 5 min par défaut). Les pods et events restent chauds.
- Natifs : `SharedInformerFactory` typée. CRD : `dynamicinformer`.
- **Transform functions obligatoires** (`SetTransform`) pour réduire la mémoire :
  - suppression de `metadata.managedFields` ;
  - suppression de l'annotation `kubectl.kubernetes.io/last-applied-configuration` ;
  - pour les Secrets : on ne garde **que les clés**, jamais les valeurs. Celles-ci ne sont récupérées qu'à la demande explicite (voir section 7.4).
- Scope : cluster-wide si RBAC le permet, sinon repli automatique sur des informers par namespace.
- **Bus de changements** : chaque informer notifie un canal à un slot (envoi non bloquant), ce qui coalesce les rafales. Côté UI, on redessine au plus toutes les 100 ms environ.

```go
type Store interface {
    List(kind resource.Kind, ns string) ([]runtime.Object, error)
    Get(kind resource.Kind, ns, name string) (runtime.Object, error)
    Watch(kind resource.Kind) (<-chan struct{}, func()) // notifs + unsubscribe
}
```

### 5.4 Rendu (`render/`)

Fonctions **pures** : objet K8s → données d'affichage. Faciles à tester avec des fixtures YAML.

```go
type Health int // OK, Warn, Bad, Done, Unknown

type Row struct {
    UID    types.UID
    Ns     string
    Name   string
    Cells  []string
    Health Health
    Age    time.Duration
}

type Column struct {
    Title    string
    MinWidth int
    Flex     int  // part de l'espace restant
    Wide     bool // visible seulement en mode wide
    Align    Align
}

type Renderer interface {
    Columns() []Column
    Row(obj runtime.Object, now time.Time) Row
    Details(obj runtime.Object) Details // sections clé/valeur pour le panneau droit
}
```

Le statut des pods reproduit la logique de `kubectl get pods` : raisons des init containers, `CrashLoopBackOff`, `Terminating`, etc. Tests table-driven obligatoires.

### 5.5 Actions

```go
type Action interface {
    ID() string                         // "pod.delete"
    Title() string                      // "Delete pod"
    Applies(k resource.Kind) bool
    Destructive() bool
    Preview(ctx context.Context, t Target) (Preview, error) // diff / résumé
    Run(ctx context.Context, t Target) error
}
```

- v1 : delete, scale, rollout restart, cordon/uncordon/drain, edit (via `$EDITOR`, puis diff, puis server-side apply), exec/shell, port-forward, copier le nom ou le YAML, déclencher un CronJob.
- Chaque `Run` d'une action d'écriture est **journalisé** par `audit/` (voir section 7.5).
- Les actions sont enregistrées dans un registre : la palette et la barre d'aide se construisent automatiquement à partir de `Applies()`.
- `exec` et `edit` suspendent le programme Bubble Tea (`tea.ExecProcess`) et rendent la main au terminal.
- Les port-forwards tournent en arrière-plan, sont listables et arrêtables, et sont tués à la sortie.

### 5.6 Logs

- Stream de un ou **plusieurs pods** (sélection multiple, ou tous les pods d'un Deployment/label selector), avec préfixe coloré par pod ou conteneur.
- Ring buffer par stream (taille configurable), recherche incrémentale, filtre regex, pause/reprise, `--previous`, timestamps on/off, wrap on/off.
- Reconnexion automatique quand un pod est recréé (pour un selector).

---

## 6. La TUI (`internal/tui`)

### 6.1 Modèle
- Un **root model** (`app.go`) qui possède : la session active, le layout, la pile de vues, la palette, les toasts, la modale de confirmation.
- Les vues implémentent une interface commune :

```go
type View interface {
    Init() tea.Cmd
    Update(tea.Msg) (View, tea.Cmd)
    View(width, height int) string
    KeyHelp() []key.Binding // alimente la barre d'aide contextuelle
    Title() string
}
```

- Navigation par **pile** : `Enter` empile (Deployment → Pods → Conteneurs) et `Esc` dépile. Fil d'Ariane dans l'en-tête.

### 6.2 Flux de données
- Les notifications du moteur deviennent des `tea.Msg` via des `tea.Cmd` qui lisent le canal de changements et se réarment après chaque message.
- Chaque message porte l'identité de sa session : on ignore les messages d'une session qui n'est plus active (après un changement de contexte).
- Aucun appel bloquant dans `Update` ou `View`. Tout I/O passe par un `tea.Cmd`.
- Un tick d'une seconde met à jour les âges, relus depuis le cache (pas cher).

### 6.3 Palette `Ctrl+K` (et `:`)
- Sources : vues/kinds (« Pods », « Deployments », CRD…), namespaces, contextes, actions applicables à la sélection, commandes globales (thème, mode wide, lecture seule, quitter).
- Fuzzy match, résultats groupés par catégorie, raccourci affiché à droite de chaque entrée.
- Historique : les entrées récentes remontent en premier.
- Compatibilité k9s : taper `:po`, `:deploy` ou `:ns` fonctionne aussi.

### 6.4 Table maison
On n'utilise pas `bubbles/table` car il faut des cellules colorées individuellement, des largeurs flexibles et de la virtualisation.
- **Rendu virtualisé** : seules les lignes visibles sont formatées (objectif : 10 000 lignes fluides).
- Colonnes : `MinWidth` et `Flex`, troncature avec `…` en tenant compte de la largeur Unicode (`go-runewidth` / `lipgloss.Width`).
- Tri par colonne (`Shift+←/→` pour choisir, `o` pour inverser), filtre fuzzy `/` sur toutes les cellules, filtre par label `l:app=api`.
- Sélection multiple (`Space`) pour les actions en lot.
- La sélection suit l'**UID** et non l'index : la ligne sélectionnée ne saute pas quand la liste change.

### 6.5 Thèmes & accessibilité
- Thèmes intégrés (sombre, clair, contraste élevé) et thèmes utilisateur en YAML.
- Détection du profil couleur (truecolor / 256 / 16) avec dégradation propre.
- Mode `--no-icons` / détection Nerd Font : fallback ASCII.
- Couleur jamais seule : le statut est toujours écrit en texte.

### 6.6 Keymap par défaut (configurable)

| Touche | Action |
|---|---|
| `Ctrl+K` / `:` | Palette |
| `/` | Filtre |
| `j k ↑ ↓`, `g G`, `Ctrl+d Ctrl+u` | Navigation |
| `Enter` / `Esc` | Entrer / revenir |
| `Tab`, `z`, `f` | Changer de panneau, replier le détail, plein écran |
| `y` | Voir YAML · `Y` copier le YAML |
| `l` | Logs · `s` shell · `e` edit · `d` delete · `r` restart · `S` scale |
| `p` | Port-forward |
| `!` | Vue sécurité de la sélection |
| `n` / `c` | Changer de namespace / contexte |
| `w` | Mode wide |
| `?` | Aide · `q` quitter |

---

## 7. Sécurité (le différenciateur)

### 7.1 RBAC (`security/rbac`)
- **« Que puis-je faire ? »** : `SelfSubjectRulesReview` sur le namespace courant, affiché comme une matrice ressources × verbes.
- **« Qui peut faire X sur Y ? »** (who-can) : analyse locale des Roles/ClusterRoles/Bindings depuis le cache. Exemple : « qui peut `get secrets` dans `payments` ? »
- **Vue d'un sujet** : tout ce qu'un ServiceAccount, User ou Group peut faire, avec signalement des permissions dangereuses : `*` sur `*`, `escalate`, `bind`, `impersonate`, `create pods/exec`, `get secrets` cluster-wide, `nodes/proxy`.
- Le ServiceAccount d'un pod est cliquable depuis sa vue détail.

### 7.2 Posture des workloads (`security/posture`)
Moteur de règles **local, sans dépendance externe**, appliqué en continu sur le cache :
- niveaux Pod Security Standards (privileged / baseline / restricted) ;
- conteneurs privilégiés, `hostPID`/`hostNetwork`/`hostIPC`, `hostPath`, capabilities ajoutées (`SYS_ADMIN`, `NET_RAW`…), `runAsRoot`, `allowPrivilegeEscalation`, `readOnlyRootFilesystem` absent ;
- images en tag `latest` ou sans digest, registry non autorisée (liste configurable) ;
- requests/limits absentes, probes absentes ;
- namespaces sans NetworkPolicy, Services `LoadBalancer`/`NodePort` exposés ;
- token de ServiceAccount monté sans nécessité (`automountServiceAccountToken`).

```go
type Severity int // Info, Low, Medium, High, Critical

type Finding struct {
    RuleID   string // "VIG-POD-001"
    Severity Severity
    Target   ObjectRef
    Title    string
    Detail   string
    Fix      string // remédiation concrète (extrait YAML si possible)
    Source   string // "posture", "rbac", "trivy", "kyverno"…
}

type Rule interface {
    ID() string
    Applies(k resource.Kind) bool
    Check(obj runtime.Object) []Finding
}
```

Les findings sont visibles à trois niveaux : badge sur la ligne, onglet Sécurité du détail, vue « Security overview » par namespace ou cluster triée par sévérité.

### 7.3 Vulnérabilités des images (`security/images`)
- v1 : si `trivy` est présent dans le `PATH`, on lance `trivy image --format json` **à la demande** (jamais automatiquement sur tout le cluster), avec un cache des résultats par **digest** sur disque, TTL 24 h.
- Si un Trivy Operator est installé (`VulnerabilityReport` CRD), on **lit ses rapports** à la place : zéro scan local.
- Ensuite : évaluer l'import de Trivy comme bibliothèque.
- Affichage : compteur Critical/High par image, liste des CVE avec la version corrigée.

### 7.4 Secrets
- Valeurs **masquées** par défaut partout (YAML, describe, détails).
- Révéler une valeur demande une action explicite (`R` sur la clé), et la valeur est re-masquée après 30 s ou au changement de vue.
- Copier une valeur dans le presse-papiers est journalisé dans l'audit, et le presse-papiers est vidé après 30 s quand le terminal le permet (OSC 52).
- Le cache ne contient jamais les valeurs (transform, section 5.3).
- Les valeurs n'apparaissent **jamais** dans les logs internes.

### 7.5 Garde-fous & audit
- **Mode lecture seule** (`--readonly`, ou par contexte dans la config) : toutes les actions d'écriture sont masquées et désactivées.
- **Contextes protégés** (config `protected: true` ou label `env=prod`) : bandeau rouge, confirmation en retapant le nom de la ressource, aucune action en lot destructrice.
- **Audit local** : chaque écriture (qui, quand, contexte, ressource, action, résultat) est ajoutée en JSONL dans `$XDG_STATE_HOME/vigie/audit.log`, consultable dans l'app.
- Vigie ne stocke **aucun** credential : il délègue entièrement au kubeconfig et aux plugins d'auth.

### 7.6 Intégrations de politiques (phase ultérieure)
- Lecture des `PolicyReport` (Kyverno, wg-policy) et des contraintes Gatekeeper : violations affichées comme des `Finding` (Source = "kyverno"/"gatekeeper").

---

## 8. Configuration

Emplacement : `$XDG_CONFIG_HOME/vigie/config.yaml`.

```yaml
ui:
  theme: dark            # dark | light | high-contrast | <fichier>
  icons: auto            # auto | nerd | ascii
  refreshMs: 100
  wide: false
contexts:
  prod-eu:
    protected: true
    readonly: false
    labels: { env: prod }
  "kind-*":
    labels: { env: dev }
cache:
  idleTTL: 5m
  sessionIdleTTL: 30m
logs:
  bufferLines: 10000
security:
  allowedRegistries: [ "ghcr.io/myorg", "registry.internal" ]
  trivy: { enabled: auto, cacheTTL: 24h }
keys:
  delete: ["d"]
aliases:
  dp: deployments
plugins:                 # cf. section 9
  requireSigned: false   # true = refuse les plugins T2/T3 non signés
  commands: []           # plugins T1 (section 9.8)
  disabled: []           # plugins installés mais désactivés
```

- Validation au chargement avec des erreurs claires (ligne, clé).
- La config est rechargée à chaud quand le fichier change.

---

## 9. Système de plugins

### 9.1 Objectifs
- Permettre d'**étendre Vigie sans modifier son code** : actions, colonnes, onglets de détail, règles de sécurité, commandes de palette, vues complètes.
- **N'importe quel langage** pour écrire un plugin, avec un SDK Go officiel pour le cas courant.
- Un plugin qui plante ou qui est lent **ne doit jamais** faire planter ou geler Vigie.
- **Modèle de permissions explicite** : un plugin déclare ce dont il a besoin, l'utilisateur valide. C'est un outil sécurité, il doit montrer l'exemple.
- **Aucune fonctionnalité intégrée n'a de privilège caché** : les fonctionnalités natives passent par les mêmes registres que les plugins (principe « dogfooding »).

### 9.2 Les quatre niveaux

| Niveau | Mécanisme | Peut faire | Isolation | Phase |
|---|---|---|---|---|
| **T1 — Commande** | Exécutable externe lancé avec des variables de template | Ajouter une action (palette + raccourci) | Aucune (processus utilisateur) | 3 |
| **T2 — RPC** | Processus séparé, **JSON-RPC 2.0 sur stdio** | Tout : actions, colonnes, onglets, findings, vues, commandes | Isolation de processus, accès aux données **via Vigie uniquement** | 6 |
| **T3 — WASM** | Module `.wasm` exécuté par `wazero` (sans CGo) | Même API que T2 | **Bac à sable réel** : pas de FS, pas de réseau, pas d'env sauf autorisation | v0.5.0 (ADR 0013) |
| **Règles Starlark** | Scripts `.star` évalués en embarqué | Règles de posture et colonnes calculées | Bac à sable (Starlark est déterministe, sans I/O) | Plus tard |

**Exclu** : le package `plugin` natif de Go (ne marche pas sous Windows, exige des versions de dépendances identiques au binaire hôte).

T2 et T3 partagent **le même protocole et le même SDK** : seul le transport change (stdio pour T2, fonctions importées/exportées pour T3). Un plugin T2 écrit en Go peut être recompilé en WASM (`GOOS=wasip1`) sans changer de code.

### 9.3 Points d'extension (contributions)

Ce qu'un plugin peut ajouter, et le registre du moteur qui le reçoit :

| Contribution | Registre | Exemple |
|---|---|---|
| `actions` | `action.Registry` | « Ouvrir dans Grafana », « Rollback Argo » |
| `columns` | `render.ColumnRegistry` | Colonne « Coût/jour » sur les pods, « Sync » pour Argo |
| `detailTabs` | `views.TabRegistry` | Onglet « Traces » d'un pod |
| `rules` | `security.RuleRegistry` | Règles de conformité internes à l'entreprise |
| `findingsProviders` | `security.ProviderRegistry` | Import des alertes Falco, des rapports d'un scanner maison |
| `commands` | palette | « Ouvrir le runbook de ce service » |
| `problemDetectors` | `problems.Merge` | Entrées du tiroir des problèmes : « release Helm en échec » |
| `views` | `views.Registry` | Vue complète (table fournie par le plugin) : « Coûts par namespace » |
| `statusSegments` | barre de statut | Badge « incident en cours » |

Chaque contribution porte une `Source` (`builtin` ou `plugin:<nom>`). L'UI affiche l'origine (petit badge, et mention dans l'aide et la palette).

### 9.4 Manifeste (`vigie-plugin.yaml`)

```yaml
apiVersion: vigie.dev/v1
name: argo-helper              # [a-z0-9-], unique
version: 1.2.0                 # semver
description: Statut de sync Argo CD et rollback
author: Jane Doe <jane@example.com>
homepage: https://github.com/jane/vigie-argo
license: Apache-2.0
vigie: ">=0.5.0"               # versions de Vigie compatibles
protocol: 1                    # version du protocole plugin

runtime:
  type: rpc                    # command | rpc | wasm
  entrypoint: ./argo-helper    # binaire (par OS/arch : voir platforms)
  platforms:
    linux/amd64: ./bin/argo-helper-linux-amd64
    darwin/arm64: ./bin/argo-helper-darwin-arm64

permissions:
  - k8s:read:argoproj.io/applications
  - k8s:read:pods
  - k8s:write:argoproj.io/applications   # pour le rollback
  - network:https://argocd.internal       # domaines autorisés (appliqué en T3)
  - ui:notify

contributes:
  columns:
    - id: argo.sync
      kind: argoproj.io/applications
      title: SYNC
      minWidth: 10
  actions:
    - id: argo.rollback
      title: "Argo: rollback"
      kinds: [argoproj.io/applications]
      key: "R"
      destructive: true
  commands:
    - id: argo.open-ui
      title: "Argo: ouvrir dans le navigateur"
```

- Les contributions sont **déclarées statiquement** : Vigie construit la palette et l'aide sans démarrer le plugin. Le processus n'est lancé qu'au premier besoin (lazy).
- Le manifeste est validé par un JSON Schema publié (`docs/plugin-manifest.schema.json`).

### 9.5 Modèle de permissions

**Liste des capacités :**

| Capacité | Signification |
|---|---|
| `k8s:read:<ressource>` | Lire / watcher ce type de ressource via Vigie (`*` autorisé mais affiché en rouge) |
| `k8s:write:<ressource>` | Créer / modifier / supprimer via Vigie |
| `k8s:exec` | Exec dans des pods |
| `k8s:secrets` | Lire les **valeurs** des Secrets (jamais accordé implicitement, même avec `k8s:read:*`) |
| `network:<url>` | Accès réseau vers ces destinations |
| `fs:read:<chemin>` / `fs:write:<chemin>` | Accès fichiers |
| `kubeconfig` | Recevoir `KUBECONFIG` et parler directement à l'API (contourne le contrôle fin, affiché comme **dangereux**) |
| `clipboard` | Écrire dans le presse-papiers |
| `ui:notify` / `ui:confirm` | Afficher des toasts / demander une confirmation |

**Application :**
- Toutes les requêtes Kubernetes d'un plugin passent par Vigie (`k8s/list`, `k8s/get`…). Vigie vérifie la capacité **avant** l'appel, puis applique en plus le RBAC réel de l'utilisateur. Un plugin ne peut jamais faire plus que l'utilisateur.
- Les écritures d'un plugin passent par le même circuit que les actions natives : **preview, confirmation, audit** (avec `source: plugin:<nom>`), et respect du mode lecture seule et des contextes protégés.
- Les valeurs de Secrets sont masquées dans toute réponse, sauf avec `k8s:secrets`.

**Honnêteté sur les limites** (à afficher dans la doc utilisateur) :
- T1/T2 sont des processus lancés avec les droits de l'utilisateur. Vigie ne leur transmet ni `KUBECONFIG` ni token (environnement filtré), mais un plugin malveillant pourrait lire `~/.kube/config` sur le disque. **Le contrôle T1/T2 repose sur la confiance** (signature + permissions déclarées).
- Seul T3 (WASM) offre une **isolation réelle** : capacités appliquées par le runtime.
- Conséquence : par défaut, les plugins T1/T2 **non signés** demandent une confirmation renforcée à l'installation.

**Consentement :**
- À l'installation, Vigie affiche le manifeste lisiblement (permissions groupées par risque) et demande validation.
- L'accord est enregistré dans `$XDG_CONFIG_HOME/vigie/plugins.lock` avec le **hash du binaire et du manifeste**.
- Si une mise à jour ajoute des permissions, Vigie redemande. Si le hash change sans mise à jour officielle, le plugin est désactivé avec un avertissement.

### 9.6 Protocole (T2/T3)

- **JSON-RPC 2.0**, framing façon LSP (`Content-Length: N\r\n\r\n<json>`) sur stdin/stdout. **stderr** = logs du plugin, redirigés vers `vigie.log` avec le préfixe du plugin.
- Bidirectionnel : Vigie appelle le plugin (hooks) et le plugin appelle Vigie (API hôte).
- Versionné par `protocol` (entier). Vigie supporte la version courante et la précédente.

**Cycle de vie :**
1. Vigie lance le processus au premier besoin (environnement filtré, répertoire de travail = dossier du plugin).
2. `initialize` (Vigie → plugin) : version de Vigie, protocole, permissions accordées, contexte actif, thème (couleurs sémantiques).
3. Le plugin répond avec ses capacités effectives (sous-ensemble du manifeste).
4. Requêtes et notifications dans les deux sens.
5. `shutdown` puis `exit`. Arrêt forcé après 2 s.
6. Plugin inactif depuis N minutes : arrêt (relancé au besoin).

**Méthodes Vigie → plugin (hooks) :**

| Méthode | Rôle | Timeout |
|---|---|---|
| `columns/compute` | Valeurs d'une colonne pour un **lot** de lignes (UIDs) | 500 ms |
| `details/render` | Contenu d'un onglet (texte stylé sémantique, ou clé/valeur) | 2 s |
| `action/preview` | Résumé ou diff avant exécution | 5 s |
| `action/run` | Exécuter l'action | 60 s (annulable) |
| `command/run` | Exécuter une commande de palette | 60 s |
| `security/check` | Findings pour un lot d'objets | 2 s |
| `problems/detect` | Entrées du tiroir des problèmes (cache de 30 s) | 5 s |
| `view/rows` | Lignes d'une vue fournie par le plugin | 2 s |
| `context/changed` | Notification : changement de contexte ou namespace | — |

**Méthodes plugin → Vigie (API hôte) :**

| Méthode | Permission requise |
|---|---|
| `k8s/list`, `k8s/get` | `k8s:read:<r>` |
| `k8s/watch` (abonnement, notifications `k8s/changed`) | `k8s:read:<r>` |
| `k8s/apply`, `k8s/patch`, `k8s/delete` | `k8s:write:<r>` (passe par preview/confirmation/audit) |
| `k8s/exec` | `k8s:exec` |
| `ui/notify` | `ui:notify` |
| `ui/confirm` | `ui:confirm` |
| `ui/openURL` | `network:<url>` |
| `clipboard/write` | `clipboard` |
| `net/fetch` | `network:<url>` (requête HTTP faite par Vigie, seul accès réseau en T3) |
| `sigstore/verify` | aucune (vérification d'une signature Sigstore sans clé par Vigie, avec sa racine de confiance : un plugin n'embarque pas la bibliothèque Sigstore) |
| `storage/get`, `storage/set` | aucune (clé-valeur privée par plugin, dans `$XDG_DATA_HOME/vigie/plugins/<nom>/state`) |

**Exemple :**

```json
→ {"jsonrpc":"2.0","id":7,"method":"columns/compute",
   "params":{"column":"argo.sync","context":"prod-eu",
             "objects":[{"uid":"a1","namespace":"argocd","name":"payments"}]}}
← {"jsonrpc":"2.0","id":7,
   "result":{"values":{"a1":{"text":"OutOfSync","health":"warn"}}}}
```

**Rendu :** un plugin ne renvoie **jamais de séquences ANSI**. Il renvoie du texte et des attributs sémantiques (`health: ok|warn|bad|done`, `emphasis`, `muted`, `code`). Vigie applique le thème : cohérence visuelle et pas d'injection de séquences terminal.

**Robustesse :**
- Timeouts par méthode (ci-dessus). Au-delà, la cellule affiche `…` puis `?`, sans jamais bloquer l'UI.
- Résultats de `columns/compute` mis en cache par `(uid, resourceVersion)`.
- Crash : toast « plugin X arrêté », redémarrage avec backoff exponentiel. Après 3 crashs en 5 min, le plugin est désactivé pour la session.
- Limites : taille max d'un message (4 Mo), nombre max de watch par plugin, débit max sur l'API hôte (token bucket).

### 9.7 SDK Go (`pkg/sdk`)

Le seul package **public** du dépôt au départ. Il cache le JSON-RPC.

```go
package main

import "github.com/<owner>/vigie/pkg/sdk"

func main() {
    p := sdk.New("argo-helper")

    p.Column("argo.sync", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
        out := map[string]sdk.Cell{}
        for _, o := range objs {
            status := o.Field("status.sync.status") // lecture d'un champ unstructured
            out[o.UID] = sdk.Cell{Text: status, Health: healthOf(status)}
        }
        return out, nil
    })

    p.Action("argo.rollback", sdk.ActionFuncs{
        Preview: func(ctx sdk.Context, t sdk.Target) (sdk.Preview, error) { /* ... */ },
        Run:     func(ctx sdk.Context, t sdk.Target) error { /* ctx.Host().K8sPatch(...) */ },
    })

    p.Serve() // stdio en T2, exports WASM en T3 (build tags)
}
```

Fournis avec le SDK :
- `sdk/testing` : un faux hôte pour tester un plugin sans Vigie ;
- `vigie plugin new <nom>` : génère un squelette (manifeste, `main.go`, Makefile, CI de release) ;
- des exemples dans `examples/plugins/` (une colonne, une action, une règle de sécurité).

Le protocole étant du JSON-RPC, des SDK Python ou TypeScript pourront venir de la communauté. La spec est publiée dans `docs/plugin-protocol.md`.

### 9.8 Plugins T1 (commande)

Pour les besoins simples, directement dans `config.yaml`, sans manifeste ni installation :

```yaml
plugins:
  commands:
    - id: stern
      title: "Logs avec stern"
      appliesTo: [pods, deployments]
      key: "L"
      command: stern
      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
      mode: foreground     # foreground (suspend la TUI) | background | output (panneau)
      confirm: false
```

- Variables : `.Context`, `.Namespace`, `.Name`, `.Kind`, `.Labels`, `.Selection` (multi).
- Les arguments sont passés **en tableau** (jamais via un shell) : pas d'injection par un nom de ressource malveillant.
- Ils passent par l'audit si `confirm: true` ou si l'action est marquée `destructive`.

### 9.9 Installation & gestion

```
vigie plugin install github.com/jane/vigie-argo@v1.2.0   # release GitHub
vigie plugin install oci://ghcr.io/jane/vigie-argo:1.2.0  # artefact OCI
vigie plugin install ./mon-plugin --dev                   # dev local, rechargement à chaud
vigie plugin list | info <nom> | enable | disable | update | remove
vigie plugin sync [plugins.lock]                         # installer le jeu de plugins de l'équipe
vigie plugin search <mots>                               # topic GitHub ou index d'équipe
```

- Emplacement : `$XDG_DATA_HOME/vigie/plugins/<nom>/<version>/`.
- **Vérification de signature cosign** (keyless, identité attendue = dépôt source) avant installation. Non signé : avertissement renforcé, et refusé si `plugins.requireSigned: true`.
- `plugins.lock` : version, hash, permissions accordées. Commitable dans un dépôt d'équipe pour partager le même jeu de plugins.
- Gestion aussi possible depuis la TUI (vue « Plugins » : état, permissions, logs, crashs).
- Pas de place de marché centralisée en v1 : un topic GitHub `vigie-plugin` et une liste dans la doc suffisent.

### 9.10 Implémentation côté hôte (`internal/core/plugin`)

```go
type Manager interface {
    Discover() ([]Manifest, error)              // lit les plugins installés + lock
    Enable(name string) error                  // enregistre les contributions statiques
    Disable(name string) error                 // les retire des registres
    Call(ctx context.Context, plugin, method string, params, result any) error
}
```

- Au démarrage : lecture des manifestes, puis enregistrement des **contributions statiques** dans les registres avec des adaptateurs (`pluginAction` implémente `action.Action` et délègue à `Call`). Les processus ne sont pas lancés.
- `internal/core/plugin/rpc` : transport JSON-RPC (framing, multiplexage des ids, annulation via `$/cancelRequest`).
- `internal/core/plugin/host` : implémentation de l'API hôte, avec le contrôle des permissions en tête de chaque méthode.
- `internal/core/plugin/wasm` : même interface de transport, au-dessus de `wazero`.
- La TUI ne sait **pas** si une contribution vient d'un plugin, sauf pour afficher le badge d'origine.

### 9.11 Ce qu'il faut préparer dès la phase 1

Même si les plugins arrivent en phase 6, ces contraintes s'appliquent **dès le début** :
1. Les actions, colonnes, onglets, règles, commandes et vues passent **toujours** par un registre. Aucune liste codée en dur dans la TUI.
2. Toute contribution porte un `ID` stable (`pod.delete`, `argo.sync`) et une `Source`.
3. Les colonnes peuvent être **asynchrones** : la table sait afficher une cellule « en attente » sans bloquer.
4. Le rendu passe par des **attributs sémantiques** (health, emphasis…), pas par des styles en dur dans les renderers.
5. Les écritures passent toutes par un circuit unique (preview, confirmation, audit), réutilisable tel quel par les plugins.
6. Les types de ressources sont manipulables en `unstructured` (nécessaire pour les CRD et pour l'API plugin).

---

## 10. Performance (objectifs mesurés)

| Métrique | Objectif |
|---|---|
| Démarrage jusqu'à la première liste (cluster moyen) | < 1,5 s |
| Changement de vue ou de namespace (cache chaud) | < 50 ms |
| Liste de 10 000 pods | défilement fluide, filtre < 100 ms |
| Mémoire (cluster de 5 000 pods) | < 250 Mo |
| CPU au repos | ~0 % (pas de polling, uniquement des watch + un tick d'1 s) |

- Benchmarks Go sur `render` et le filtrage, profiling `pprof` activable via `--pprof :6060` (les profils CPU portent le label `plugin=<module>` pour le temps passé dans chaque plugin WASM).
- Faux cluster à grande échelle pour les tests : fake clientset alimenté par un générateur de N pods.

### Mesures

Sur un Mac Apple Silicon, `vigie -A` sans plugin contre un faux API server (`go run ./test/scale`), dans un terminal de 170×45. Mémoire : empreinte physique médiane, celle que montre le Moniteur d'activité. « Avant » : sans le partage des champs et des textes, ni `GOGC=50`.

| Pods | Changements/s | Mémoire avant | Mémoire | CPU avant | CPU |
|---|---|---|---|---|---|
| 5 000 | 0 | 373 Mo | 249 Mo | 2 % | 3 % |
| 10 000 | 20 | 740 Mo | 447 Mo | 11 % | 14 % |

L'objectif de mémoire est tenu de justesse à 5 000 pods, sans plugin. Le prix est un ramasse-miettes plus fréquent, donc un peu plus de CPU ; `GOGC=100` rend l'ancien réglage.

---

## 11. Qualité & conventions

- **Go** : dernière version stable. `gofmt`, `golangci-lint` strict (errcheck, revive, gocritic, depguard pour la règle des couches, gosec).
- **Erreurs** : wrap systématique (`fmt.Errorf("...: %w", err)`), pas de `panic` hors `main`. Côté UI, les erreurs deviennent des toasts ou une ligne d'erreur, jamais un crash.
- **Pas d'état global** : dépendances injectées (Manager, Store, Registry…).
- **Contexte** : chaque opération réseau prend un `context.Context` annulable (changement de vue = annulation).
- **Logs internes** : `slog` vers `$XDG_STATE_HOME/vigie/vigie.log`. `klog` (utilisé par client-go) est redirigé vers ce fichier ou vers `io.Discard`, **sinon l'écran est corrompu**.
- **Tests** :
  - `render/` et `security/posture` : table-driven avec fixtures YAML dans `testdata/` ;
  - `cache/` et `action/` : fake clientset ;
  - TUI : `teatest` + golden files pour les vues principales ;
  - e2e : `kind` en CI (job séparé), scénario démarrage → navigation → logs → delete confirmé.
  - parcours (`make smoke`, `test/smoke`) : le vrai binaire avec ses plugins, tous les écrans et leurs onglets, en grand et en petit terminal, avec un budget mémoire et CPU au repos.
- **CI** (GitHub Actions) : lint, tests, `govulncheck`, build multi-OS, e2e kind.
- **Commits** : Conventional Commits (`feat:`, `fix:`, `refactor:`…).
- **Makefile** : `build`, `run`, `test`, `lint`, `e2e`, `kind-up`, `kind-down`, `release-snapshot`.

---

## 12. Distribution

- GoReleaser : binaires Linux/macOS/Windows (amd64/arm64), Homebrew tap, `.deb`/`.rpm`, image OCI minimale (distroless).
- Signature **cosign** (keyless), **SBOM** CycloneDX via syft, provenance SLSA. Un outil sécurité se doit d'avoir une supply chain irréprochable.
- `vigie version` affiche la version, le commit, la date et la version de client-go.

---

## 13. Roadmap

### Phase 0 — Fondations
- [x] Repo, `go.mod`, Makefile, `.golangci.yml` (avec depguard), CI de base.
- [x] `cmd/vigie` avec cobra : `--context`, `-n`, `-A`, `--kubeconfig`, `--readonly`, `version`.
- [x] Redirection klog et slog vers un fichier.
- [x] `docs/adr/0001-go-bubbletea.md`, `0002-engine-ui-separation.md`.

### Phase 1 — MVP « meilleur que k9s pour lister des pods »
- [x] `core/cluster` : chargement du kubeconfig, ouverture d'une session. Découverte des kubeconfigs de `~/.kube`, chacun isolé, et démarrage même si le cluster courant ne répond pas (ADR 0011).
- [x] `core/cache` : informer pods + transform + bus de changements coalescé.
- [x] `core/render` : renderer pods (statut façon kubectl), tests table-driven.
- [x] `tui` : root model, en-tête (contexte, cluster, namespace), table maison virtualisée, barre d'aide contextuelle.
- [x] Filtre fuzzy `/`, palette `Ctrl+K` (namespaces, contextes, quitter), changement de contexte à chaud.
- [x] Sélection qui suit l'UID, mode wide, thème sombre et clair.
- **Critère de sortie** : utilisable au quotidien pour surveiller des pods sur un vrai cluster, sans corruption d'écran, CPU nul au repos.

### Phase 2 — Navigation complète
- [x] Registre de ressources + discovery + renderers natifs principaux (Deployments, StatefulSets, DaemonSets, Jobs, CronJobs, Services, Ingress, ConfigMaps, Secrets masqués, Nodes, Namespaces, Events, PVC).
- [x] CRD via `additionalPrinterColumns`.
- [x] Informers à la demande avec TTL.
- [x] Pile de navigation (Deployment → Pods → Conteneurs), fil d'Ariane.
- [x] Panneau détail : YAML coloré, describe, events filtrés par UID.

### Phase 3 — Actions & logs
- [x] Registre d'actions + modale de confirmation + preview (diff).
- [x] delete, scale, restart, edit (`$EDITOR` + diff + SSA), exec, port-forward, cordon/drain, trigger CronJob.
- [x] Logs multi-pods avec recherche, filtre, pause, previous.
- [x] Audit JSONL, mode lecture seule, contextes protégés.
- [x] Plugins T1 (commandes dans `config.yaml`, section 9.8).

### Phase 4 — Sécurité
- [x] Moteur de règles posture + règles PSS de base + vue « Security overview ».
- [x] Tiroir « Problèmes » en bas de chaque écran (ce qui est en échec, tous types confondus), vue `:problems`, compteur dans l'en-tête, `vigie problems` (ADR 0008).
- [x] Interface à plat (fonds en couches, thème « graphite ») (ADR 0009).
- [x] Écrans par application : cartes `:apps`, frise `:timeline`, flux `:flow` (touche `a`), historique des pannes en mémoire (ADR 0016).
- [x] Monitoring du cluster : vue `:cluster` (évolution CPU, mémoire et disque du cluster et des nœuds, PVC les plus pleins), historique en mémoire depuis le lancement, saturations signalées dans les problèmes (ADR 0010).
- [x] RBAC : matrice « mes droits », who-can, vue d'un sujet, permissions dangereuses.
- [x] Images : intégration Trivy CLI / Trivy Operator, cache par digest.
- [x] Badges de findings dans les listes, onglet Sécurité du détail.

### Phase 5 — Confort & écosystème
- [x] Multi-panneaux redimensionnables à la souris, plein écran.
- [x] Métriques (metrics-server) : colonnes CPU/RAM + sparklines.
- [x] Alias, keymap configurable, thèmes utilisateur.
- [x] PolicyReports Kyverno/Gatekeeper.
- [x] Impersonation en lecture seule (`--as`), contextes épinglés (watchdog), comparaison de deux contextes `:diff` et onglet « Exposure » (ADR 0012).
- [x] Plugins WASM (T3) avec isolation réelle, `problems/detect`, Secrets par type, actions sur les lignes de vues, `vigie plugin sync` et `search`, SDK en module séparé (ADR 0013).
- [x] Release signée (GoReleaser, cosign, SBOM, Homebrew). *(pipeline prêt et vérifié en snapshot ; première release à publier en poussant un tag)*

### Phase 6 — Plugins RPC
- [x] Spec du protocole (`docs/plugin-protocol.md`) et JSON Schema du manifeste.
- [x] `internal/core/plugin` : manifestes, lock, enregistrement des contributions statiques, transport JSON-RPC, API hôte avec contrôle des permissions.
- [x] Robustesse : timeouts, cache des colonnes, redémarrage avec backoff, limites.
- [x] `pkg/sdk` + `pkg/sdk/sdktest` (ADR 0007) + `vigie plugin new` + 3 plugins d'exemple.
- [x] `vigie plugin install/list/remove…`, vérification cosign, écran de consentement, vue « Plugins » dans la TUI.
- [x] Migrer au moins une fonctionnalité native en plugin interne pour valider l'API (dogfooding).
- **Critère de sortie** : un plugin tiers (colonne + action + règle) s'installe, demande ses permissions, fonctionne, et son crash ne gêne pas Vigie.

### Plus tard (hors v1)
- Règles de sécurité et colonnes calculées en Starlark.
- Vue graphe des relations (Ingress → Service → Pods → Node) en ASCII.
- Multi-cluster simultané (même vue sur plusieurs contextes).
- Frontend GUI (Wails) ou web réutilisant `internal/core` (à extraire alors en `pkg/`).

---

## 14. Glossaire rapide

- **Informer** : composant client-go qui fait un `list` puis un `watch` et maintient un cache local à jour.
- **Transform** : fonction appliquée à chaque objet avant sa mise en cache (réduit la mémoire, retire les données sensibles).
- **SSA** : Server-Side Apply.
- **PSS** : Pod Security Standards (privileged / baseline / restricted).
- **Finding** : résultat d'un contrôle de sécurité, avec sévérité et remédiation.
