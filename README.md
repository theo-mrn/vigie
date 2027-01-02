# Vigie ⎈

> *La vigie : le poste d'observation en haut du mât, d'où l'on voit venir les problèmes avant tout le monde.*

**Vigie** est un client Kubernetes en terminal, rapide et **pensé sécurité d'abord**. Il garde la vitesse de k9s et y ajoute une UX actuelle (palette de commandes `Ctrl+K`, panneaux côte à côte, souris, thèmes) et une couche DevSecOps intégrée : analyse RBAC, posture des workloads (Pod Security Standards), vulnérabilités des images, secrets masqués, garde-fous sur les clusters de prod, journal d'audit local.

[![ci](https://github.com/theo-mrn/vigie/actions/workflows/ci.yml/badge.svg)](https://github.com/theo-mrn/vigie/actions/workflows/ci.yml)
[![SLSA 3](https://slsa.dev/images/gh-badge-level3.svg)](https://slsa.dev)
[![Licence](https://img.shields.io/badge/licence-Apache--2.0-blue)](LICENSE)

## Aperçu

Une interface « à plat » : pas de cadres, des zones séparées par des fonds teintés (thème « graphite » par défaut), une navigation au clavier, un tiroir qui liste ce qui est en échec et une vue `:cluster` qui suit l'évolution du CPU, de la mémoire et du disque. Schéma de l'écran :

```
 vigie   kind-vigie-dev › ns payments    Pods                 ✗ 1 critical  ◐ 2 warnings
  Pods (6)                                             Details  YAML  Events  Logs
    NAME                     READY  STATUS             Usage
  ▌● api-69648cfcb6-6wd7j    1/1    Running            CPU   101m  10% of limit
   ✗ crasher-5cf59869fc-74…  0/1    CrashLoopBackOff   Metadata
   ● db-0                    1/1    Running            Name  api-69648cfcb6-6wd7j
  Problems (3) · 1 critical · 2 warnings
   ✗ po  crasher-5cf59869fc-74xm4  CrashLoopBackOff    last exit: Error (exit 1)
 ◈ 10 findings: Container may run as root · Privilege escalation allowed · Image not pinned
  ⏎  containers   l  logs   d  delete   e  edit   s  shell   ^K  palette   ?  help
```

Les captures texte de l'application réelle sont produites par les tests de bout en bout (`VIGIE_E2E_SNAPSHOTS=dir make e2e`). Le thème `high-contrast` et les terminaux à 16 couleurs gardent des cadres.

Suppression sur un contexte protégé : l'en-tête passe en rouge (`! PROD`), l'aperçu dit ce qui va se passer, et il faut retaper le nom :

```
+- Delete -------------------------------------------------------------------+
| ! Protected context kind-vigie-dev                                         |
|                                                                            |
| Delete pod payments/e2e-victim-a50dd979 (context kind-vigie-dev):          |
|   • payments/e2e-victim-a50dd979: not managed by a controller: it will NOT |
| be recreated                                                               |
| Dependents are deleted in the background by the garbage collector.         |
| This cannot be undone.                                                     |
| # audited · recorded in the audit log                                      |
|                                                                            |
| Type e2e-victim-a50dd979 to confirm:                                       |
| ›                                                                          |
|                                                                            |
| ⏎ confirm  |  esc cancel                                                   |
+----------------------------------------------------------------------------+
```

## Ce que fait Vigie

**Ce qui est en échec, d'un coup d'œil**
- Le **tiroir Problèmes**, en bas de chaque écran, rassemble tout ce qui ne va pas dans le namespace, tous types confondus : pods en CrashLoop / ImagePull / OOMKilled, non planifiables ou bloqués, deployments, statefulsets et daemonsets incomplets, jobs en échec, nœuds NotReady ou sous pression, PVC bloqués, events Warning récents, et les Applications Argo CD, Certificates cert-manager, ressources Flux et CloudNativePG en échec.
- Chaque ligne donne la **raison concrète** (code de sortie, message du scheduler, condition). `P` y place le focus : `Entrée` ouvre l'objet, `l` ses logs, `Échap` revient à la liste. Les états transitoires ont un délai de grâce : pas de bruit pendant un déploiement. Le tiroir disparaît quand tout va bien ; `:problems` ouvre la liste complète en plein écran.
- La touche `a` montre le namespace **par application** : une carte chacune (`:apps`), leur état dans le temps (`:timeline`), puis le chemin des requêtes jusqu'aux bases (`:flow`).
- Le compteur `✗ 2 critical ◐ 5 warnings` reste visible dans l'en-tête sur tous les écrans. `vigie problems` donne le même rapport en ligne de commande (`--json`, `--fail-on critical` pour les scripts).

**Rapide et découvrable**
- Tout est servi depuis un cache local alimenté par des watch : aucune navigation n'attend le réseau, l'UI ne gèle jamais.
- Palette `Ctrl+K` (ou `:`) floue : vues, namespaces, contextes, actions, commandes. `:po`, `:deploy`, `:ns` fonctionnent comme dans k9s.
- Liste + panneau de détail (Détails, YAML, Describe, Events, Logs, Sécurité, Utilisé par, Exposition), pile de navigation (Deployment → Pods → Conteneurs), filtre flou et par label (`l:app=api`), tri, sélection multiple, souris.
- Logs multi-pods en direct : pause, recherche, conteneur précédent, JSON coloré et filtré par champ (`level=error status>=500`), events Kubernetes intercalés.
- `:find` (`Ctrl+F`) cherche un nom, une image, une IP ou une clé dans tout le cache.
- Plusieurs clusters : jusqu'à 5 contextes surveillés en arrière-plan avec alerte, et `:diff` compare deux contextes.

**Sûr par défaut**
- Aucune écriture sans **aperçu et confirmation**. Sur un contexte protégé (config ou label `env=prod`), on **retape le nom** de la ressource et les suppressions en lot sont refusées.
- **Mode lecture seule** global (`--readonly`) ou par contexte : les actions d'écriture disparaissent et le moteur les refuse.
- **`--as`** montre le cluster sous une autre identité (utilisateur, ServiceAccount), toujours en lecture seule.
- **Journal d'audit** local (JSONL) de chaque écriture : qui, quand, contexte, ressource, action, résultat.
- **Secrets** : valeurs jamais mises en cache ni journalisées, révélées sur demande (`R`) puis re-masquées après 30 s ; une copie est auditée et le presse-papiers est vidé après 30 s.
- Vigie ne stocke **aucun credential** : il s'appuie sur votre kubeconfig et vos plugins d'authentification.

**Sécurité intégrée**
- **Posture** des workloads, en continu et en local : 35 règles (`VIG-POD-*`, `VIG-PSS-*`, `VIG-IMG-*`, `VIG-NET-*`, `VIG-ADM-*`), plus les vôtres en CEL — conteneurs privilégiés, `hostPath`, capabilities, PSS baseline/restricted, images `latest`, registries non autorisées, Services exposés…
- **RBAC** : « mes droits » dans le namespace, « qui peut faire X sur Y ? », tout ce qu'un sujet peut faire, permissions dangereuses (`VIG-RBAC-*`) et chemins d'attaque (`VIG-PATH-*`).
- **Exposition réseau** : le chemin d'Internet jusqu'au pod (Ingress, Gateway API, LoadBalancer) et l'effet des NetworkPolicies. Ce qui est exposé **et** vulnérable remonte en tête (`VIG-TOX-001`).
- **En CI** : `vigie security -f ./k8s/ --fail-on high`, sorties SARIF, JSON et Markdown, baseline.
- **Images** : vulnérabilités via Trivy (CLI, à la demande, cache par digest) ou les rapports d'un Trivy Operator.
- Badges de findings dans les listes, onglet Sécurité, vue « Security overview » triée par sévérité.

## Installation

Chaque release est signée (cosign keyless), accompagnée de SBOM CycloneDX et d'une provenance SLSA niveau 3 : voir [Vérifier une release](#vérifier-une-release).

**Script d'installation** (Linux, macOS ; amd64, arm64) — sans root, installe dans `~/.local/bin` :

```sh
curl -fsSL https://raw.githubusercontent.com/theo-mrn/vigie/main/install.sh | sh
```

Le script prend la dernière release, vérifie toujours le SHA-256 de l'archive et, si `cosign` est installé, la signature de `checksums.txt` (identité : le workflow de release de ce dépôt). Options, après `sh -s --` : `--version 1.2.0`, `--bin-dir /usr/local/bin` (sudo seulement si le dossier n'est pas accessible en écriture), `--require-signature` (refuse d'installer sans vérification cosign), `--uninstall`. Lisez-le avant de l'exécuter : il fait moins de 350 lignes de `sh` POSIX.

**Homebrew** (macOS, Linux)

```sh
brew install --cask theo-mrn/tap/vigie
```

**Debian / Ubuntu, Fedora / RHEL** — paquets attachés à chaque [release](https://github.com/theo-mrn/vigie/releases) :

```sh
sudo apt install ./vigie_<version>_amd64.deb
sudo dnf install ./vigie-<version>-1.x86_64.rpm
```

**Binaire** (Linux, macOS, Windows ; amd64, arm64) — binaire statique, sans dépendance :

```sh
VERSION=<version>   # sans le « v »
curl -LO "https://github.com/theo-mrn/vigie/releases/download/v${VERSION}/vigie_${VERSION}_linux_amd64.tar.gz"
tar xzf "vigie_${VERSION}_linux_amd64.tar.gz" vigie && sudo install vigie /usr/local/bin/
```

**Image OCI** (distroless, non-root, multi-arch) :

```sh
docker run --rm -it \
  -v ~/.kube/config:/home/nonroot/.kube/config:ro \
  -v vigie-state:/home/nonroot/.local/state \
  ghcr.io/theo-mrn/vigie:latest
```

Le volume `vigie-state` conserve le journal d'audit entre deux exécutions. L'image ne contient pas les plugins d'authentification (`aws`, `gke-gcloud-auth-plugin`, `kubelogin`…) : pour les clusters qui en ont besoin, préférez le binaire.

**Depuis les sources** (Go ≥ 1.26) :

```sh
go install github.com/theo-mrn/vigie/cmd/vigie@latest
# ou, depuis un clone : installe dans ~/.local/bin (PREFIX=/usr/local pour changer)
make install
```

Ensuite, `vigie` suffit, sans argument : il ouvre le contexte courant et retrouve tous vos kubeconfigs (voir [plusieurs clusters](docs/user-guide.md#plusieurs-kubeconfigs-et-clusters)).

## Vérifier une release

```sh
VERSION=<version>   # sans le « v »
# 1. La signature de checksums.txt a été produite par le workflow de release de ce dépôt, à ce tag
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity "https://github.com/theo-mrn/vigie/.github/workflows/release.yml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt

# 2. Vos fichiers correspondent aux checksums signés
sha256sum --ignore-missing -c checksums.txt

# 3. Provenance SLSA : construit par GitHub Actions depuis ce dépôt, à ce tag
slsa-verifier verify-artifact "vigie_${VERSION}_linux_amd64.tar.gz" \
  --provenance-path vigie.intoto.jsonl \
  --source-uri github.com/theo-mrn/vigie --source-tag "v${VERSION}"

# 4. Image OCI : signature et provenance
cosign verify "ghcr.io/theo-mrn/vigie:${VERSION}" \
  --certificate-identity "https://github.com/theo-mrn/vigie/.github/workflows/release.yml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
slsa-verifier verify-image "ghcr.io/theo-mrn/vigie@sha256:<digest>" \
  --source-uri github.com/theo-mrn/vigie --source-tag "v${VERSION}"
```

Les SBOM (`*.cdx.json`) sont listés dans `checksums.txt`, donc couverts par la même signature. Détails : [modèle de sécurité](docs/security-model.md#vérifier-une-release).

## Démarrage rapide

```sh
vigie                              # contexte courant du kubeconfig
vigie --context prod-eu -n payments
vigie -A --readonly                # tous les namespaces, aucune écriture possible
vigie problems -A                  # ce qui est en échec, sans ouvrir l'UI (--json, --fail-on critical)
vigie config init                  # crée un config.yaml commenté (0600)
vigie version                      # version, commit, date, client-go, plateforme
```

Les flags sont compatibles avec kubectl : `--kubeconfig`, `--context`, `-n/--namespace`, `-A/--all-namespaces`. Autres flags : `--readonly`, `--config`, `--no-icons`, `--log-file`, `--log-level`, `--pprof`.

## Raccourcis clavier

Les plus utiles (la barre du bas montre ceux qui s'appliquent à la sélection, `?` les affiche tous) :

| Touche | Action | | Touche | Action |
|---|---|---|---|---|
| `Ctrl+K` / `:` | Palette / commande | | `d` | Supprimer |
| `/` | Filtre (`l:app=api` pour les labels) | | `e` | Éditer (`$EDITOR`, diff, apply) |
| `j` `k` `↑` `↓` `g` `G` | Se déplacer | | `s` | Shell dans le conteneur |
| `Ctrl+d` `Ctrl+u` | Page suivante / précédente | | `S` | Scale |
| `Enter` / `Esc` | Entrer / revenir | | `r` | Rollout restart |
| `Tab` `z` `f` | Panneau, replier le détail, plein écran | | `p` | Port-forward |
| `[` `]` | Onglet précédent / suivant | | `Y` | Copier le YAML |
| `y` `l` `!` | YAML, logs, sécurité de la sélection | | `t` | Déclencher un CronJob |
| `n` / `c` | Namespace / contexte | | `C` `U` `D` | Cordon, uncordon, drain (nœuds) |
| `P` | Tiroir des problèmes (focus, masquer) | | `a` | Par application : cartes, frise, flux |
| `Space` | Marquer (actions en lot) | | `R` | Révéler une valeur de Secret (30 s) |
| `<` `>` `o` | Colonne de tri, inverser | | `i` | Scanner les images (onglet Sécurité) |
| `w` | Mode wide | | `?` / `q` | Aide / quitter |

Tous les raccourcis se reconfigurent dans `config.yaml` (`keys:`). Liste complète : [guide utilisateur](docs/user-guide.md#raccourcis-clavier).

## Configuration

```sh
vigie config init       # écrit un fichier commenté avec les valeurs par défaut
vigie config path       # où Vigie lit sa configuration
vigie config validate   # erreurs avec ligne et clé, code de sortie non nul
vigie config view       # configuration effective (fichier + défauts)
```

Exemple : protéger la prod et passer les clusters partagés en lecture seule.

```yaml
contexts:
  "arn:aws:eks:*:cluster/prod-*":
    labels: { env: prod }        # env=prod => contexte protégé
  "staging-*":
    readonly: true
security:
  allowedRegistries: ["ghcr.io/myorg", "registry.internal"]
  excludeNamespaces: [kube-system]
```

Référence complète : [docs/configuration.md](docs/configuration.md). La configuration est rechargée à chaud.

## Plugins

Dès aujourd'hui, les **plugins T1** ajoutent des actions qui lancent une commande externe sur la sélection, déclarées dans `config.yaml` :

```yaml
plugins:
  commands:
    - id: stern
      title: "Logs avec stern"
      appliesTo: [pods, deployments]
      key: "L"
      command: stern
      args: ["-n", "{{.Namespace}}", "{{.Name}}", "--context", "{{.Context}}"]
```

Les arguments sont passés en tableau, jamais via un shell. Un plugin T1 tourne **avec vos droits** : Vigie ne lui transmet ni `KUBECONFIG` ni token, mais il peut lire ce que vous pouvez lire. Les plugins RPC (T2) s'installent avec `vigie plugin install` (signature cosign vérifiée, écran de consentement, `plugins.lock`) : voir [docs/plugins.md](docs/plugins.md). Les plugins WASM (T3) s'installent de la même façon et sont les seuls **vraiment isolés** : sans accès au disque ni au réseau hors de leurs permissions. `vigie plugin search` en trouve, `vigie plugin sync` installe ceux de votre équipe.

Le [kit d'équipe](examples/team/) donne un `config.yaml` modèle et la marche à suivre pour que toute l'équipe ait les mêmes plugins.

## Documentation

- [Guide utilisateur](docs/user-guide.md) : navigation, palette, logs, actions et garde-fous, vues sécurité, dépannage.
- [Configuration](docs/configuration.md) : toutes les clés, avec leurs valeurs par défaut.
- [Modèle de sécurité](docs/security-model.md) : menaces, ce que Vigie ne stocke jamais, audit, plugins, vérification des releases.
- [Architecture](docs/ARCHITECTURE.md) et [décisions (ADR)](docs/adr/).

## Contribuer

```sh
make test         # tests unitaires
make lint         # golangci-lint (dont la règle de séparation moteur/UI)
make kind-up      # cluster kind local avec des workloads d'exemple
make e2e          # tests de bout en bout sur ce cluster
make smoke        # ouvre tous les écrans du vrai binaire et cherche les erreurs
```

Voir [CONTRIBUTING.md](CONTRIBUTING.md). Vulnérabilités : [SECURITY.md](SECURITY.md) (signalement privé, pas d'issue publique).

## Licence

Apache-2.0
