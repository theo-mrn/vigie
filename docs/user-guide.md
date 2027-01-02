# Guide utilisateur

Ce guide couvre l'utilisation quotidienne de Vigie. La configuration est détaillée dans [configuration.md](configuration.md), les garanties de sécurité dans [security-model.md](security-model.md).

- [Lancer Vigie](#lancer-vigie)
- [L'écran](#lécran)
- [Problèmes : ce qui est en échec](#problèmes--ce-qui-est-en-échec)
- [Monitoring du cluster](#monitoring-du-cluster)
- [Plusieurs clusters : watchdog et comparaison](#plusieurs-clusters--watchdog-et-comparaison)
- [Voir le cluster comme quelqu'un d'autre](#voir-le-cluster-comme-quelquun-dautre)
- [Naviguer](#naviguer)
- [La palette](#la-palette)
- [Filtrer, trier, sélectionner](#filtrer-trier-sélectionner)
- [Le panneau de détail](#le-panneau-de-détail)
- [Logs](#logs)
- [Actions et garde-fous](#actions-et-garde-fous)
- [Secrets](#secrets)
- [Vues sécurité](#vues-sécurité)
- [`vigie security` : l'audit en ligne de commande](#vigie-security--laudit-en-ligne-de-commande)
- [Raccourcis clavier](#raccourcis-clavier)
- [Dépannage](#dépannage)

## Lancer Vigie

```sh
vigie                                  # contexte courant, namespace du contexte (« vigie . » marche aussi)
vigie --context prod-eu -n payments    # contexte et namespace explicites
vigie -A                               # tous les namespaces
vigie --readonly                       # aucune écriture possible, quel que soit le contexte
vigie --kubeconfig ~/.kube/autre.yaml
```

| Flag | Rôle |
|---|---|
| `--kubeconfig` | ce seul kubeconfig (défaut : `$KUBECONFIG`, plusieurs chemins possibles, sinon `~/.kube/config` plus les kubeconfigs trouvés dans `~/.kube`) |
| `--context` | contexte du kubeconfig |
| `-n`, `--namespace` | namespace d'ouverture (incompatible avec `-A`) |
| `-A`, `--all-namespaces` | ouvre sur tous les namespaces |
| `--readonly` | désactive toutes les actions d'écriture |
| `--as`, `--as-group` | ouvre Vigie sous une autre identité, en lecture seule (voir [plus bas](#voir-le-cluster-comme-quelquun-dautre)) |
| `--config` | fichier de configuration (voir `vigie config path`) |
| `--no-icons` | symboles ASCII au lieu des icônes |
| `--log-file`, `--log-level` | journal interne (`debug`, `info`, `warn`, `error`) |
| `--pprof :6060` | expose pprof, pour le profilage uniquement |

Vigie se connecte au contexte **avant** de prendre l'écran : si votre plugin d'authentification (EKS, GKE, AKS, OIDC…) demande quelque chose, répondez dans le terminal, puis l'interface s'affiche.

Si le cluster du contexte courant ne répond pas, Vigie s'ouvre quand même, sur l'écran « No active Kubernetes session » qui donne la raison : `c` choisit un autre contexte.

### Plusieurs kubeconfigs et clusters

Sans `--kubeconfig` ni `$KUBECONFIG`, Vigie lit `~/.kube/config` **et** les autres kubeconfigs rangés dans `~/.kube` :

- `~/.kube/*config` (par exemple `wl-config`), `*.yaml`, `*.yml`, `*.kubeconfig` ;
- tout fichier de `~/.kube/configs/` et de `~/.kube/config.d/`.

Les sauvegardes (`config.backup-…`, `config.bak`), les fichiers cachés et les fichiers qui ne sont pas des kubeconfigs sont ignorés.

**Chaque fichier reste isolé** : Vigie ne fusionne jamais un fichier découvert avec un autre. Deux fichiers k3s qui nomment tous les deux leur cluster et leur utilisateur `default` gardent chacun leur serveur et leurs identifiants. Un contexte dont le nom est déjà pris apparaît sous la forme `<nom>@<fichier>`, par exemple `default@wl-config`. C'est ce nom qu'il faut utiliser dans `--context` et dans la section `contexts:` de la configuration.

`c` (ou `Ctrl+K` puis la catégorie Contexts) liste tous les contexts, avec le fichier d'origine de ceux qui ne viennent pas de `~/.kube/config` ; taper le nom du fichier les trouve aussi. Changer de contexte est instantané pour un cluster déjà ouvert pendant la session : sa connexion et son cache restent chauds. Vigie ne modifie jamais vos kubeconfigs, ni le `current-context` de kubectl.

Avec `$KUBECONFIG`, Vigie lit exactement les fichiers listés, comme kubectl : la découverte est désactivée, sauf si `kubeconfig.paths` est réglé (voir [configuration](configuration.md#kubeconfig)).

Sous-commandes : `vigie problems`, `vigie security`, `vigie version [--json]`, `vigie config init|path|validate|view`, `vigie completion bash|zsh|fish|powershell`.

## L'écran

```
 ⎈ vigie   kind-vigie-dev › ns payments    Pods          ✗ 1 critical  ◐ 2 warnings   ← en-tête
 OVERVIEW               ▏ Pods (6)                         Details  YAML  Events  Logs
 Problems         3 ✗   ▏   NAME                  STATUS   Usage
 Security               ▏ ▌● api-69648cfcb6-6wd7j Running  CPU   101m  10% of limit
                        ▏  ✗ crasher-5cf59869fc   CrashLo… Metadata
 WORKLOADS              ▏                                  …
▍Pods             6 ✗   ▏ +3 columns              1 of 6
 Deployments      3       Problems (3) · 1 critical · 2 warnings      ← tiroir des problèmes
 …                        ✗ po  crasher-5cf59869fc  CrashLoopBackOff  BackOff: …
 ◈ 10 findings: Container may run as root · Privilege escalation allowed · …   ← ligne sécurité de la sélection
  ⏎  containers   l  logs   d  delete   e  edit   ^K  palette   ?  help       ← actions possibles
```

L'interface est « à plat » : pas de cadres, des zones séparées par des fonds teintés. La zone principale est sur le fond de base ; l'en-tête, le tiroir et les barres du bas sont un ton plus sombres ; le panneau de détail un ton plus clair. Le panneau qui a le clavier porte un trait bleu sur son bord gauche. Le thème `high-contrast` et les terminaux à 16 couleurs gardent des cadres.

- **En-tête** : contexte, cluster (s'il diffère du contexte), namespace, fil d'Ariane de la pile de vues, compteur de problèmes. Badges `READ-ONLY` (lecture seule) et `PROD` (contexte protégé, tout l'en-tête passe en rouge).
- **Navigation** : pas de menu, tout passe par le clavier. `:` suivi d'un type (`:deploy`, `:svc`, `:nodes`) ou d'une vue (`:cluster`, `:problems`) l'ouvre, `Ctrl+K` cherche dans tout.
- **Liste** au centre, **panneau de détail** à droite (replié automatiquement sous 100 colonnes).
- **Ligne sécurité** : résumé des findings de la sélection, ou du namespace.
- **Barre d'aide** : les raccourcis qui s'appliquent à la sélection. `?` affiche l'aide complète.
- **Couleur = sens**, mais jamais seule : chaque statut est aussi écrit (`Running`, `CrashLoopBackOff`) et précédé d'un symbole (`+` OK, `~` transitoire, `x` problème en mode ASCII).
- Taille minimale du terminal : en dessous, Vigie l'indique au lieu de dessiner un écran illisible.

Icônes : Unicode par défaut, glyphes Nerd Font avec `ui.icons: nerd` (ou `VIGIE_NERD_FONT=1`), ASCII avec `--no-icons`, `ui.icons: ascii` ou une locale non UTF-8. Thèmes : `dark` (« graphite », par défaut sur fond sombre), `light`, `high-contrast`, ou un fichier (voir [configuration](configuration.md#ui)). La palette propose « Theme: next » pour en changer à la volée.

## Problèmes : ce qui est en échec

Un **tiroir** en bas de chaque écran, sous la liste, les logs ou toute autre vue, liste ce qui demande une intervention dans le namespace courant, tous types confondus. `n` change de namespace, `-A` couvre tout le cluster. Les nœuds apparaissent dans tous les namespaces, car un nœud NotReady explique souvent le reste. Le tiroir prend au plus un quart de l'écran, affiche « +N more » s'il en reste, et disparaît quand rien n'est en échec.

| Objet | Signalé quand |
|---|---|
| Pod | conteneur en `CrashLoopBackOff`, `ImagePullBackOff`, `CreateContainerConfigError`… (critique, raison : code de sortie, `OOMKilled`, nombre de redémarrages) ; non planifiable (critique, message du scheduler) ; `Pending`, `ContainerCreating`, non prêt ou bloqué en `Terminating` au-delà du délai de grâce ; redémarré dans l'heure ; `Failed` / `Evicted` |
| Deployment, StatefulSet, DaemonSet | réplicas manquants alors qu'aucun de leurs pods n'explique pourquoi, `ProgressDeadlineExceeded`, `ReplicaFailure` (quota, admission) |
| Job | en échec (pour un CronJob : seulement si sa dernière exécution a échoué) |
| HPA | bloqué à `maxReplicas`, ou incapable de calculer sa cible (`ScalingActive=False`) |
| PDB | aucune interruption permise alors que le workload est actif (un drain serait bloqué) |
| Webhook d'admission | `failurePolicy: Fail` vers un Service sans endpoint prêt : les écritures qu'il couvre sont refusées (critique) |
| Nœud | `NotReady`, injoignable, `NetworkUnavailable`, pression mémoire / disque / PID, cordonné ; mémoire ≥ 90 % de l'allocatable (critique dès 97 %), CPU ≥ 90 % en moyenne sur 5 minutes, disque ≥ 85 % (critique dès 95 %) |
| PVC | `Lost`, ou `Pending` avec un consommateur ou un event d'échec de provisionnement ; rempli à 90 % ou plus (critique dès 97 %) |
| Event | `Warning` des 15 dernières minutes sur un objet sans autre problème (sondes en échec, `FailedMount`, HPA…) |
| Argo CD, cert-manager, Flux, CloudNativePG, External Secrets | application `Degraded` / `OutOfSync` / synchro en échec ; condition `Ready=False` prolongée ou `Stalled` |

Règles pour garder le signal :

- **Délai de grâce** de 3 minutes pour les états transitoires (démarrage, rollout, pod qui vient de passer non prêt), d'une minute pour un pod non planifiable (le temps qu'un autoscaler ajoute un nœud).
- **Un objet, une ligne**, avec son problème le plus grave. Un workload n'est listé que si aucun de ses pods ne l'est déjà : la ligne du pod porte la raison concrète, et la colonne OWNER (mode wide) indique le workload.
- Le symbole et la couleur donnent la sévérité : `✗` critique (cassé maintenant), `◐` avertissement (dégradé ou à risque).

Touches du tiroir :

- `P` lui donne le focus (ou un clic) ; `↑` `↓` choisissent la ligne ;
- `Entrée` ouvre l'objet dans la liste de son type, pour son détail, ses actions et ses enfants ;
- `l` ouvre ses logs ;
- `Échap` rend le focus à la vue ;
- `P` à nouveau masque le tiroir.

L'en-tête garde toujours le compteur, `✗ 2 critical ◐ 5 warnings` ou `● healthy`. Pour une longue liste, `:problems` ouvre la vue complète en plein écran, avec le panneau de détail de l'objet sélectionné.

En ligne de commande, `vigie problems` affiche le même rapport sans ouvrir l'interface :

```sh
vigie problems -A                         # tout le cluster
vigie problems -n payments --json         # pour un script
vigie problems -A --fail-on critical      # code de sortie 1 s'il y a un problème critique (CI, cron)
```

## Par application : cartes, frise et flux

La touche `a` ouvre les cartes (écran « Apps ») ; `a` à nouveau passe à la frise, puis au flux, sur la même application. `:apps`, `:timeline` et `:flow` les ouvrent directement, et `Échap` en sort. Une application est un Deployment, un StatefulSet, un DaemonSet ou la ressource d'un opérateur qui gère des pods.

- **Cartes** (`:apps`) : les applications en panne d'abord, en grand, avec la dernière ligne écrite avant le crash, depuis quand, les pods, le CPU et la mémoire. Les autres sont en petit. Les flèches passent d'une carte à l'autre.
- **Frise** (`:timeline`) : une bande par application, verte, orange ou rouge, avec les rollouts, les redémarrages et les avertissements. En dessous, ce qui est arrivé à l'application choisie. `w` change la fenêtre (1 h, 6 h, 24 h), `←` `→` déplacent dans le temps.
- **Flux** (`:flow`) : des entrées (Ingress, HTTPRoute, LoadBalancer, NodePort) aux Services, aux applications et à ce qu'elles utilisent. `←` `→` suivent les liens.

Partout, `Entrée` ouvre l'objet, `l` ses logs, et les actions habituelles s'appliquent.

À savoir :

- l'historique de la frise est gardé **en mémoire, depuis le lancement de Vigie** (24 h au plus). Les points gris marquent le temps que Vigie n'a pas observé ;
- les liens **en pointillés** du flux sont devinés à partir des adresses dans les variables d'environnement. Une adresse rangée dans un ConfigMap ou un Secret ne donne pas de lien ;
- un lien rouge (« refused », « timeout ») signifie que l'application en panne nomme ce Service dans son erreur.

## Monitoring du cluster

`:cluster` montre l'évolution des ressources du cluster :

- deux graphiques, **CPU** et **mémoire**, en pourcentage de l'allocatable des nœuds, avec la valeur actuelle et le min, la moyenne et le max sur la fenêtre. `w` change la fenêtre : 15 min, 1 h ou 2 h ;
- le **disque** cumulé des nœuds ;
- le tableau des **nœuds** : statut, rôles, CPU, mémoire et disque de chacun ;
- les **PVC les plus pleins**, avec le nœud qui les monte.

`Tab` passe d'un tableau à l'autre, et `Entrée` ouvre le nœud ou le PVC dans sa liste.

L'historique est gardé **en mémoire, depuis le lancement de Vigie** (2 h au plus) : Vigie relève les métriques des nœuds toutes les 15 s, même quand la vue est fermée, et le disque toutes les minutes. Rien n'est écrit sur disque : l'historique repart de zéro au lancement suivant.

D'où viennent les chiffres :

- CPU et mémoire viennent de **metrics-server**. Sans lui, la vue l'indique à la place des graphiques ;
- le disque des nœuds et des PVC vient de l'**API stats du kubelet** (`nodes/<nœud>/proxy/stats/summary`), qui demande le droit `get` sur `nodes/proxy`. Sans ce droit, la vue l'indique ; le reste fonctionne.

Les saturations (mémoire, CPU ou disque d'un nœud, PVC presque plein) apparaissent aussi dans le [tiroir des problèmes](#problèmes--ce-qui-est-en-échec).

## Plusieurs clusters : watchdog et comparaison

### Watchdog

Épinglez jusqu'à **5 contextes** pour garder un œil sur eux pendant que vous travaillez ailleurs : `Ctrl+K`, puis « Watchdog: pin prod-eu » (« unpin » pour retirer). `ui.pinnedContexts` fixe la liste dans la configuration.

Quand un contexte épinglé **passe au rouge**, Vigie affiche une notification et fait sonner le terminal, une fois par passage. Ce qui était déjà en échec au lancement n'est pas signalé : ouvrez le contexte pour le voir.

Épingler un contexte ouvre une connexion à ce cluster et surveille les types de ressources qui servent au tiroir des problèmes.

### Comparer deux contextes : `:diff`

`:diff` compare l'objet sélectionné, ou tout le namespace, avec un autre contexte. Types comparés : Deployments, StatefulSets, DaemonSets, ConfigMaps, Services et Ingress. Vigie signale les écarts d'images, de réplicas, de requests / limits, de variables d'environnement et de findings de sécurité. Les champs propres à chaque cluster (IP, révisions, statut) sont ignorés.

| Touche | Action |
|---|---|
| `Entrée` / `Échap` | détail d'un objet / retour à la liste |
| `o` | comparer avec le contexte suivant |
| `s` | inverser les deux côtés |
| `y` | diff YAML |
| `e` | montrer aussi les objets identiques |
| `r` | relire |

Les deux clusters sont lus directement, à ce moment-là. Un type que vous n'avez pas le droit de lire est indiqué comme **non comparé**, jamais comme absent. Les Secrets ne se comparent pas.

## Voir le cluster comme quelqu'un d'autre

Pour vérifier ce qu'un ServiceAccount ou un utilisateur voit vraiment :

```sh
vigie --as payments/api                       # un ServiceAccount : ns/nom ou sa:ns/nom
vigie --as alice --as-group developers        # un utilisateur et ses groupes
```

Dans l'interface : `Ctrl+K`, « Impersonate ServiceAccount / User… ». L'en-tête affiche alors `as: …` et `READ-ONLY`. « Stop impersonation », ou choisir à nouveau le contexte courant, revient à votre identité. La palette ne propose que les types que cette identité peut lister.

- La session est **toujours en lecture seule**, plugins compris.
- C'est l'API server qui applique les droits : la réponse est celle du cluster, pas un calcul de Vigie. Votre compte doit avoir le verbe `impersonate`.
- Le watchdog continue sous votre propre identité.

## Naviguer

- `j`/`k` ou `↓`/`↑`, `g`/`G` (début/fin), `Ctrl+d`/`Ctrl+u` (page). La souris sélectionne et fait défiler.
- `Enter` **descend** : Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, Service, Node ou Namespace → ses pods ; CronJob → ses Jobs ; Pod → ses conteneurs ; Enter sur un conteneur ouvre ses logs.
- `Esc` **remonte**. S'il y a un filtre, `Esc` l'efface d'abord ; s'il y a des lignes marquées, il les démarque.
- `n` change de namespace, `c` de contexte (changement à chaud : la nouvelle session s'ouvre en arrière-plan, l'ancienne reste en cache un moment).
- `Tab` passe de la liste au panneau de détail, `z` replie/déplie le détail, `f` met le panneau courant en plein écran.

La sélection suit l'objet (son UID), pas sa position : quand la liste change, la ligne sélectionnée ne saute pas.

Ressources intégrées (alias entre parenthèses) : Pods (`po`), Deployments (`deploy`, `dp`), StatefulSets (`sts`), DaemonSets (`ds`), ReplicaSets (`rs`), Jobs (`job`), CronJobs (`cj`), HPA (`hpa`), PDB (`pdb`), Services (`svc`), Ingress (`ing`), Endpoints (`ep`), EndpointSlices (`eps`), NetworkPolicies (`netpol`), ConfigMaps (`cm`), Secrets, PVC (`pvc`), PV (`pv`), StorageClasses (`sc`), Nodes (`no`), Namespaces (`ns`), Events (`ev`), ServiceAccounts (`sa`), Roles (`role`), RoleBindings (`rb`), ClusterRoles (`cr`), ClusterRoleBindings (`crb`), CRD (`crd`), webhooks d'admission (`vwc`, `mwc`), ValidatingAdmissionPolicies (`vap`) et leurs bindings (`vapb`). Gateway API et VPA ont un affichage dédié quand leurs CRD sont installées. Les ressources découvertes sur le cluster (CRD comprises, avec leurs `additionalPrinterColumns`) sont aussi disponibles.

Si votre RBAC interdit de lister une ressource, la vue le dit clairement (« forbidden ») au lieu d'échouer.

## La palette

`Ctrl+K` ouvre la palette ; `:` l'ouvre en mode commande. Tout y est : vues, ressources, namespaces, contextes, actions applicables à la sélection, commandes globales. La recherche est floue, les résultats sont groupés par catégorie, le raccourci de chaque entrée est affiché à droite, et les entrées récentes remontent.

| Tapez | Pour |
|---|---|
| `:po`, `:deploy`, `:svc`, `:ns`… | ouvrir une ressource (alias k9s) |
| `:apps`, `:timeline`, `:flow` | les applications en cartes, dans le temps, en schéma (aussi `a`) |
| `:find` | recherche dans tout le cache (aussi `Ctrl+F`) |
| `:diff` | comparer avec un autre contexte |
| `:security` | vue « Security overview » |
| `:can` | « My permissions » (ce que vous pouvez faire) |
| `:who` | « Who can… » |
| `:pf` | port-forwards en cours |
| `:audit` | journal d'audit |
| `delete`, `scale`… | lancer une action sur la sélection |
| `theme`, `wide`, `quit`… | commandes globales |

Vos propres alias se déclarent dans `config.yaml` (`aliases: { dp: deployments }`).

## Filtrer, trier, sélectionner

- `/` filtre la liste. Les termes séparés par des espaces sont cherchés en flou dans toutes les cellules (tous doivent correspondre). `Enter` valide, `Esc` efface.
- **Filtre par label** : `l:app=api`, `l:app=api,tier!=db`, `l:team` (label présent), `l:!canary` (label absent). Se combine avec les termes : `api l:tier=web`.
- **Tri** : `>`/`<` (ou `Shift+→`/`Shift+←`) choisissent la colonne, `o` inverse l'ordre.
- **Sélection multiple** : `Space` marque une ligne, `Ctrl+Space` efface les marques. Les actions s'appliquent alors aux lignes marquées.
- `w` affiche les colonnes « wide » (comme `kubectl -o wide`).

### Chercher partout : `:find`

`Ctrl+F` (ou `:find`) cherche dans **tous les types déjà en cache** : un nom, une image (`nginx:1.25`), une IP de pod ou de Service, une clé de ConfigMap ou de Secret, une annotation. `Entrée` ouvre l'objet. Aucune requête n'est faite : un type jamais ouvert n'est pas couvert.

## Le panneau de détail

Onglets (`[` / `]` ou `Shift+Tab`) : **Details** (champs structurés, liens cliquables vers le namespace, le contrôleur, le nœud, le ServiceAccount), **YAML** (coloré, secrets masqués), **Describe** (comme `kubectl describe`, chargé à la demande), **Events** (events de cet objet, du plus récent au plus ancien), **Logs**, **Security** (findings de l'objet et vulnérabilités de ses images), **Used by** et **Exposure**. Quand la place manque, la barre garde l'onglet actif et ses voisins ; `‹` et `›` signalent les autres.

**Used by** répond à « qui utilise ceci ? » : les workloads qui montent un ConfigMap, un Secret ou un PVC, ceux qui tournent avec un ServiceAccount et les bindings qui le visent, les Ingress et les pods d'un Service. `Entrée` ouvre l'objet. La même information apparaît dans l'aperçu d'un `delete`.

**Exposure** (pods, workloads, Services) répond à « est-ce exposé ? » :

- la chaîne complète, `Internet → Gateway / Ingress / LoadBalancer → Service → Endpoints → Pods → Node`, avec l'hôte et les ports ;
- les **NetworkPolicies** qui s'appliquent au pod et leur effet, en entrée et en sortie : ouvert, limité au cluster, restreint à certaines sources, ou tout refusé.

Ce calcul est local, à partir des objets Kubernetes. Il ne voit ni les règles propres à un CNI (Cilium, Calico), ni un pare-feu ou un load balancer externe, et suppose que le CNI applique les NetworkPolicies.

`y` ouvre directement l'onglet YAML, `Y` copie le YAML dans le presse-papiers (via OSC 52, qui fonctionne aussi en SSH et dans tmux si `set-clipboard` est activé).

## Logs

`l` ouvre les logs de la sélection : un pod (tous ses conteneurs), un workload ou un Service (tous ses pods), ou les pods marqués. `Enter` sur un conteneur ouvre les logs de ce seul conteneur. Les 200 dernières lignes de chaque conteneur sont chargées, puis le flux suit en direct ; le tampon garde `logs.bufferLines` lignes (10 000 par défaut).

| Touche | Action |
|---|---|
| `Space` | pause / reprise (le flux continue d'être lu) |
| `/` | rechercher, puis `n` / `N` pour la correspondance suivante / précédente |
| `&` | filtre : expression régulière ou champs (voir ci-dessous) |
| `e` | intercaler les events Kubernetes (`OOMKilled`, `Unhealthy`…) à leur place dans le temps |
| `E` | exporter les lignes affichées vers un fichier |
| `p` | instance précédente du conteneur (après un crash) |
| `t` | horodatages |
| `w` | retour à la ligne |
| `s` | préfixes pod/conteneur |
| `c` | copier les lignes affichées |
| `Esc` | fermer |

Les lignes **JSON** sont reconnues et colorées. Le filtre `&` comprend leurs champs, comme ceux au format logfmt ; les termes se combinent :

```
level=error                     champ (expression régulière, casse ignorée si tout est en minuscules)
level=(warn|error) status>=500  plusieurs conditions ; comparaisons : >= <= > <
path!=/healthz timeout          exclusion, plus un mot dans la ligne
```

Les séquences de contrôle du terminal présentes dans les logs sont neutralisées avant affichage : un conteneur ne peut pas piloter votre terminal.

## Actions et garde-fous

Toutes les écritures (les vôtres comme celles des plugins) passent par **un seul circuit** : aperçu → confirmation → exécution → audit.

| Action | Touche | S'applique à |
|---|---|---|
| Delete | `d` | toute ressource supprimable (« Force delete » sans délai de grâce dans la palette, pour les pods) |
| Edit | `e` | ouvre l'objet dans `$EDITOR`, montre le diff, applique en server-side apply après confirmation |
| Shell | `s` | pods (choix du conteneur) |
| Debug container / Debug node | `x` | pods : conteneur éphémère avec vos outils, utile pour une image distroless ; nodes : pod de debug sur le nœud, supprimé à la sortie |
| Copy files | palette | pods : copie un fichier ou un dossier depuis ou vers un conteneur (qui doit fournir `tar`) |
| Scale | `S` | Deployments, StatefulSets, ReplicaSets |
| Rollout restart | `r` | Deployments, StatefulSets, DaemonSets |
| Rollback | `u` | Deployments, StatefulSets, DaemonSets : choix de la révision, diff avant confirmation |
| Pause / Resume rollout | `p` / `R` | Deployments |
| Port-forward | `p` | pods (liste et arrêt : `:pf`, puis `x`). Le tunnel se rétablit seul si le pod est recréé |
| Trigger now | `t` | CronJobs (crée un Job) |
| Cordon / Uncordon / Drain | `C` / `U` / `D` | Nodes |
| Copy name / Copy YAML | palette / `Y` | toute ressource |
| Export incident bundle | `E` | toute ressource |

**Profils de port-forward** : déclarez vos tunnels habituels dans [`portForwardProfiles`](configuration.md#profils-de-port-forward), puis lancez-les ensemble avec « Start port-forward profile: … » dans la palette.

**Incident bundle** : un rapport à joindre à un ticket, en Markdown (presse-papiers ou fichier) ou en `.tar.gz`. Il contient le problème, le YAML nettoyé, les events, les 200 dernières lignes de logs et les findings. Les valeurs des Secrets n'y figurent jamais ; **relisez quand même les logs**, une application peut y écrire ses propres secrets.

**Drain** : l'aperçu signale les PDB qui bloqueront l'éviction et les pods qui ne seront pas recréés.

**L'aperçu** dit ce qui va se passer, y compris les conséquences : « not managed by a controller: it will NOT be recreated », nombre de pods touchés, diff pour un edit ou un scale. Il précise aussi si l'action sera auditée.

**Confirmation** :
- par défaut, un dialogue `y` / `n` (le bouton « Cancel » a le focus) ;
- sur un **contexte protégé**, toute écriture demande de **retaper le nom** de la ressource (le nom du contexte pour une sélection multiple) ; une réponse vide ou fausse est refusée ;
- sur un contexte protégé, les **actions destructrices en lot** sont refusées.

**Contexte protégé** : `protected: true` dans la config, ou un label `env=prod` / `env=production` (voir [configuration](configuration.md#contexts)). L'en-tête passe en rouge avec le badge `PROD`, et un message le rappelle quand vous basculez dessus.

**Lecture seule** : `--readonly` (tous les contextes) ou `readonly: true` sur un contexte. Le badge `READ-ONLY` s'affiche, les actions d'écriture disparaissent de la barre d'aide et de la palette, et le moteur refuse de les exécuter même si on les lui demande directement.

**Journal d'audit** : chaque écriture est ajoutée, sur une ligne JSON, à :

| OS | Fichier |
|---|---|
| Linux | `~/.local/state/vigie/audit.log` (`$XDG_STATE_HOME/vigie/audit.log`) |
| macOS | `~/Library/Application Support/vigie/audit.log` |
| Windows | `%LOCALAPPDATA%\vigie\audit.log` |

Le fichier est créé en `0600` dans un dossier `0700`, tourne à 10 Mio (3 fichiers gardés), et accepte plusieurs Vigie en parallèle. Chaque entrée contient : horodatage UTC, utilisateur OS, utilisateur Kubernetes, contexte, cluster, action, source (`builtin` ou `plugin:<nom>`), cibles, paramètres (ceux qui ressemblent à des secrets sont caviardés), résultat (`ok`, `error`, `blocked`, `cancelled`), durée, version de Vigie. La vue `:audit` affiche les entrées récentes.

```sh
jq -r 'select(.result != "ok") | [.time, .context, .actionID, .error] | @tsv' ~/.local/state/vigie/audit.log
```

## Secrets

- Les valeurs des Secrets sont **masquées partout** : liste, YAML, describe, détails.
- Elles ne sont **jamais dans le cache** : Vigie les retire des objets avant de les garder en mémoire.
- `R` sur une clé (onglet Details d'un Secret) **révèle** cette valeur : elle est lue à ce moment-là sur l'API server, puis re-masquée après **30 s**, ou dès que vous changez de sélection, d'onglet ou de vue.
- `c` **copie** la valeur : l'action est **auditée** (sans la valeur), et le presse-papiers est **vidé après 30 s**.
- Les valeurs n'apparaissent jamais dans le journal interne, ni dans l'audit, ni dans les messages.

## Vues sécurité

### Findings

Vigie évalue en continu, en local et sans dépendance externe, des règles de posture sur les objets du cache. Chaque finding a un identifiant stable, une sévérité, une explication et une remédiation concrète (souvent un extrait YAML). On les voit à trois niveaux :

- **badge** dans la colonne `SEC` des listes (par exemple `2M 8L` : 2 medium, 8 low ; `.` = aucun) ;
- **onglet Security** du détail (ou `!`) ;
- **`:security`** : tous les findings du namespace (ou du cluster avec `-A`), triés par sévérité.

Règles de posture (sévérité de base ; certains findings sont relevés ou abaissés selon ce qui est trouvé) :

| ID | Règle | Sévérité |
|---|---|---|
| `VIG-POD-001` | Privileged container | critical |
| `VIG-POD-002` | Host PID namespace shared | high |
| `VIG-POD-003` | Host network namespace shared | high |
| `VIG-POD-004` | Host IPC namespace shared | high |
| `VIG-POD-005` | hostPath volume | medium |
| `VIG-POD-006` | Dangerous capabilities added | high |
| `VIG-POD-007` | Container may run as root | medium |
| `VIG-POD-008` | Privilege escalation allowed | medium |
| `VIG-POD-009` | Writable root filesystem | low |
| `VIG-POD-010` | Host port exposed | medium |
| `VIG-POD-011` | Seccomp profile missing or disabled | low |
| `VIG-POD-012` | AppArmor disabled | medium |
| `VIG-POD-013` | Custom SELinux options | medium |
| `VIG-POD-014` | Unmasked /proc mount | high |
| `VIG-POD-015` | Unsafe sysctls | medium |
| `VIG-POD-016` | Windows HostProcess container | critical |
| `VIG-POD-017` | Capabilities not dropped | low |
| `VIG-POD-018` | Missing resource requests or limits | low |
| `VIG-POD-019` | Missing health probes | low |
| `VIG-POD-020` | Service account token automounted | low |
| `VIG-POD-021` | Secret exposed as environment variable | low |
| `VIG-POD-022` | Default service account used | low |
| `VIG-PSS-001` | Fails Pod Security Standard "baseline" | high |
| `VIG-PSS-002` | Fails Pod Security Standard "restricted" | info |
| `VIG-IMG-001` | Mutable image tag | medium |
| `VIG-IMG-002` | Image not pinned by digest | low |
| `VIG-IMG-003` | Image from unapproved registry (si `security.allowedRegistries` est renseigné) | high |
| `VIG-NET-001` | Namespace without NetworkPolicy | medium |
| `VIG-NET-002` | Service exposed through a load balancer | medium |
| `VIG-NET-003` | Service exposed on node ports | medium |
| `VIG-NET-004` | Ingress without TLS | medium |
| `VIG-NET-005` | Service with externalIPs | medium |
| `VIG-ADM-001` | Webhook with failurePolicy Fail does not exclude kube-system | high |
| `VIG-ADM-002` | ValidatingAdmissionPolicyBinding is not enforcing Deny | medium |
| `VIG-ADM-003` | ValidatingAdmissionPolicy uses failurePolicy Ignore | medium |

Les règles `VIG-POD-*` et `VIG-PSS-*` s'appliquent aux pods et aux templates de pods des Deployments, StatefulSets, DaemonSets, ReplicaSets, Jobs et CronJobs : le finding vise l'objet qui porte la spec. Pour désactiver une règle ou exclure des namespaces : `security.disabledRules` et `security.excludeNamespaces`.

**Vos propres règles** s'écrivent en CEL, le langage des ValidatingAdmissionPolicies : voir [`security.customRules`](configuration.md#règles-de-posture-en-cel).

### Combinaisons toxiques (`VIG-TOX-001`)

En tête de `:security`, en critique : les workloads **exposés hors du cluster** qui cumulent au moins un facteur aggravant — CVE critique, conteneur privilégié ou accès à l'hôte, ServiceAccount dangereux. Ce sont les premiers à corriger. Les CVE ne comptent que si les images ont été analysées (Trivy Operator, ou scan local).

### RBAC

- **`:can` — My permissions** : ce que vous pouvez faire dans le namespace courant (`SelfSubjectRulesReview`), en matrice ressources × verbes.
- **`:who` — Who can…** : tapez `verbe ressource [namespace]`, par exemple `get secrets payments`. La réponse est calculée localement à partir des Roles, ClusterRoles et bindings en cache. `Enter` sur un sujet ouvre la vue de ce sujet.
- **Vue d'un sujet** : tout ce qu'un ServiceAccount, un User ou un Group peut faire, au niveau du cluster et par namespace. On y arrive aussi depuis le ServiceAccount d'un pod (lien dans l'onglet Details) ou depuis un binding.

Permissions dangereuses signalées :

| ID | Règle |
|---|---|
| `VIG-RBAC-001` | Full admin rights (`*` on `*`) |
| `VIG-RBAC-002` | Can escalate RBAC privileges (`escalate`) |
| `VIG-RBAC-003` | Can bind any role (`bind`) |
| `VIG-RBAC-004` | Can impersonate users, groups or service accounts |
| `VIG-RBAC-005` | Can exec or attach into pods |
| `VIG-RBAC-006` | Can create workloads |
| `VIG-RBAC-007` | Can read secrets |
| `VIG-RBAC-008` | Can proxy to kubelets (`nodes/proxy`) |
| `VIG-RBAC-009` | Can mint service account tokens |
| `VIG-RBAC-010` | Can modify RBAC roles or bindings |
| `VIG-RBAC-011` | Can modify admission webhooks or policies |
| `VIG-RBAC-012` | Can create PersistentVolumes |
| `VIG-RBAC-013` | Can approve certificate signing requests |
| `VIG-RBAC-014` | Binding references a missing role |
| `VIG-RBAC-015` | Permissions granted to anonymous or all authenticated users |

**Chemins d'attaque** : Vigie suit aussi les enchaînements qui mènent d'un ServiceAccount à un compte plus puissant, et affiche chaque étape.

| ID | Chemin |
|---|---|
| `VIG-PATH-001` | créer ou modifier un workload qui tourne avec un ServiceAccount privilégié |
| `VIG-PATH-002` | lire le Secret, ou créer le token, d'un ServiceAccount privilégié |
| `VIG-PATH-003` | exec dans un pod qui tourne avec un ServiceAccount privilégié |
| `VIG-PATH-004` | modifier le RBAC jusqu'à cluster-admin |
| `VIG-PATH-005` | impersonation jusqu'à cluster-admin |

La sévérité dépend de la portée : un droit accordé par un ClusterRoleBinding est plus grave que le même droit dans un seul namespace.

### Images et vulnérabilités (`VIG-CVE-001`)

- Si un **Trivy Operator** est installé, Vigie lit ses `VulnerabilityReport` : aucun scan local.
- Sinon, si `trivy` est dans le `PATH` (`security.trivy.enabled: auto`), `i` dans l'onglet Security lance `trivy image` **à la demande** sur les images de la sélection, jamais automatiquement sur tout le cluster. Les résultats sont mis en cache **par digest** pendant 24 h (`security.trivy.cacheTTL`) dans `$XDG_CACHE_HOME/vigie/trivy` (`~/.cache/vigie/trivy` sous Linux, `~/Library/Caches/vigie/trivy` sous macOS).
- L'onglet affiche les compteurs Critical/High par image et la liste des CVE avec la version corrigée.

## `vigie security` : l'audit en ligne de commande

Les mêmes règles, sans ouvrir l'interface, sur un cluster ou sur des manifests :

```sh
vigie security -A                                          # tout le cluster
vigie security -f ./k8s/ --fail-on high                    # des fichiers, sans cluster
helm template ./chart | vigie security -f - --format sarif # l'entrée standard, vers SARIF
```

| Flag | Rôle |
|---|---|
| `-f`, `--file` | fichier, dossier ou `-` (répétable). Aucun accès au cluster |
| `--format` | `table`, `json`, `sarif` (GitHub Code Scanning, GitLab), `markdown` (rapport d'audit) |
| `--fail-on` | code de sortie 1 dès cette sévérité : `critical`, `high`, `medium`, `low`, `info` |
| `--ignore-rule`, `--exclude-namespace` | règles et namespaces à ignorer |
| `--write-baseline`, `--baseline` | enregistre les findings actuels, puis n'échoue que sur les nouveaux |
| `--timeout` | délai maximal de lecture du cluster (45 s par défaut) |

Pour adopter l'outil en CI sans tout corriger d'abord : `vigie security -f ./k8s/ --write-baseline baseline.json` une fois, commitez le fichier, puis `vigie security -f ./k8s/ --baseline baseline.json --fail-on medium` à chaque build.

En mode manifests, les combinaisons toxiques ne couvrent que les Deployments et les pods isolés.

## Raccourcis clavier

Valeurs par défaut ; chaque nom (première colonne) se reconfigure dans `config.yaml` sous `keys:` (voir [configuration](configuration.md#keys)).

| Nom | Touches | Rôle |
|---|---|---|
| `palette` | `Ctrl+K` | palette |
| `command` | `:` | palette en mode commande |
| `filter` | `/` | filtre (recherche dans les logs) |
| `up` / `down` | `k` `↑` / `j` `↓` | ligne précédente / suivante |
| `top` / `bottom` | `g` `Home` / `G` `End` | début / fin |
| `pageUp` / `pageDown` | `Ctrl+u` `PgUp` / `Ctrl+d` `PgDn` | page précédente / suivante |
| `enter` | `Enter` | ouvrir / descendre |
| `back` | `Esc` | revenir (efface d'abord filtre et marques) |
| `nextPanel` | `Tab` | changer de panneau |
| `collapse` | `z` | replier le détail |
| `fullscreen` | `f` | plein écran |
| `prevTab` / `nextTab` | `[` `Shift+Tab` / `]` | onglet précédent / suivant |
| `yaml` | `y` | onglet YAML |
| `logs` | `l` | logs |
| `security` | `!` | onglet Security |
| `find` | `Ctrl+F` | recherche dans tout le cache |
| `apps` | `a` | applications : cartes, puis frise, puis flux |
| `namespace` | `n` | changer de namespace |
| `context` | `c` | changer de contexte |
| `problems` | `P` | tiroir des problèmes : focus, puis masquer |
| `wide` | `w` | colonnes wide (vue Cluster : fenêtre de temps 15 min, 1 h, 2 h) |
| `mark` | `Space` | marquer une ligne |
| `clearMarks` | `Ctrl+Space` | effacer les marques |
| `sortNext` / `sortPrev` | `Shift+→` `>` / `Shift+←` `<` | colonne de tri |
| `sortReverse` | `o` | inverser le tri |
| `help` | `?` | aide complète |
| `quit` | `q` `Ctrl+C` | quitter (`Ctrl+C` quitte toujours) |
| `logPause` | `Space` | logs : pause |
| `logFilter` | `&` | logs : filtre (expression régulière ou champs) |
| `logNext` / `logPrev` | `n` / `N` | logs : correspondance suivante / précédente |
| `logTimestamps` | `t` | logs : horodatages |
| `logWrap` | `w` | logs : retour à la ligne |
| `logPrevious` | `p` | logs : instance précédente |
| `logPrefix` | `s` | logs : préfixes |
| `logCopy` | `c` | logs : copier |
| `logEvents` | `e` | logs : intercaler les events |
| `logExport` | `E` | logs : exporter vers un fichier |
| `reveal` | `R` | révéler une valeur de Secret |
| `scan` | `i` | scanner les images (onglet Security) |
| `stop` | `x` `d` | arrêter (port-forward) |

Les actions ont leur propre touche, reconfigurable par identifiant (`resource.delete`) ou par verbe (`delete`) : `d` delete, `e` edit, `s` shell, `S` scale, `r` rollout restart, `u` rollback, `p` port-forward (pause du rollout sur un Deployment), `R` reprise du rollout, `x` debug, `E` incident bundle, `Y` copy YAML, `t` trigger, `C` cordon, `U` uncordon, `D` drain. Les plugins T1 déclarent la leur (`key:`).

## Dépannage

**Où sont les fichiers ?**

| | Linux | macOS |
|---|---|---|
| Configuration | `~/.config/vigie/config.yaml` | `~/.config/vigie/config.yaml` s'il existe, sinon `~/Library/Application Support/vigie/config.yaml` |
| Journal interne | `~/.local/state/vigie/vigie.log` | `~/Library/Application Support/vigie/vigie.log` |
| Audit | `~/.local/state/vigie/audit.log` | `~/Library/Application Support/vigie/audit.log` |
| Cache Trivy | `~/.cache/vigie/trivy/` | `~/Library/Caches/vigie/trivy/` |

`vigie config path` donne le chemin exact de la configuration ; les variables `XDG_CONFIG_HOME`, `XDG_STATE_HOME` et `XDG_CACHE_HOME` sont respectées.

**Le journal interne.** Vigie n'écrit jamais sur la sortie standard pendant que l'interface tourne (ça corromprait l'écran) : tout part dans `vigie.log`, y compris les messages de client-go et la sortie d'erreur des plugins d'authentification. Pour un diagnostic :

```sh
vigie --log-level debug --log-file /tmp/vigie.log
tail -f /tmp/vigie.log      # dans un autre terminal
```

**Problèmes courants**

| Symptôme | Piste |
|---|---|
| `load config …: invalid config` au démarrage | `vigie config validate` donne chaque erreur avec sa ligne et sa clé. Les clés inconnues sont des erreurs (fautes de frappe). |
| Une modification de `config.yaml` est ignorée | Le fichier est rechargé à chaud, mais une version invalide est refusée et l'ancienne est gardée : voir `vigie.log` ou `vigie config validate`. |
| L'écran se brouille avec un plugin d'auth exec | Signalez-le : la sortie d'erreur est normalement redirigée vers `vigie.log`. En attendant, authentifiez-vous avant (`kubectl get ns`). |
| Une vue affiche « forbidden » | Votre RBAC ne permet pas de lister cette ressource. `:can` montre ce que vous pouvez faire. |
| Les actions d'écriture n'apparaissent pas | Mode lecture seule : badge `READ-ONLY`, flag `--readonly` ou `readonly: true` sur le contexte (`vigie config view`). |
| Une vue est presque vide, l'en-tête affiche `as:` | Vous voyez le cluster sous une autre identité : « Stop impersonation » dans la palette. |
| Je dois retaper le nom pour supprimer | Le contexte est protégé (`protected: true` ou label `env=prod`). C'est voulu. |
| Pas de CVE dans l'onglet Security | Ni Trivy Operator ni `trivy` dans le `PATH`, ou `security.trivy.enabled: false`. Le scan local ne part qu'avec `i`. |
| Icônes illisibles (carrés) | `--no-icons`, ou `ui.icons: ascii`. Les glyphes Nerd Font ne sont utilisés qu'avec `ui.icons: nerd` ou `VIGIE_NERD_FONT=1`. |
| Couleurs fades | Le terminal n'annonce pas le truecolor : Vigie se replie sur 256 ou 16 couleurs. Vérifiez `COLORTERM=truecolor`. |
| Copie vers le presse-papiers sans effet | Le terminal doit accepter OSC 52 ; dans tmux : `set -g set-clipboard on`. |

Un bug ? Ouvrez une issue avec `vigie version --json` et l'extrait pertinent de `vigie.log` (relisez-le avant : il contient des noms de ressources et de contextes). Une vulnérabilité ? Voir [SECURITY.md](../SECURITY.md).
