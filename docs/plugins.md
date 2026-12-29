# Plugins

Ce guide couvre l'installation et la gestion des plugins (T2, processus RPC, et T3, modules WebAssembly isolés), puis l'écriture et la publication d'un plugin. Les plugins T1 (commandes déclarées dans `config.yaml`) sont décrits dans [configuration.md](configuration.md#plugins-t1-pluginscommands). Le protocole est spécifié dans [plugin-protocol.md](plugin-protocol.md), les garanties de sécurité générales dans [security-model.md](security-model.md).

- [Installer un plugin](#installer-un-plugin)
- [Consentement et permissions](#consentement-et-permissions)
- [Ce que Vigie ne garantit pas](#ce-que-vigie-ne-garantit-pas)
- [Chercher un plugin](#chercher-un-plugin)
- [Gérer les plugins installés](#gérer-les-plugins-installés)
- [Le fichier plugins.lock (équipes)](#le-fichier-pluginslock-équipes)
- [Signatures : ce qui est vérifié](#signatures--ce-qui-est-vérifié)
- [Écrire un plugin](#écrire-un-plugin)
- [Publier un plugin](#publier-un-plugin)
- [Dépannage](#dépannage)

## Installer un plugin

```sh
vigie plugin install github.com/jane/vigie-argo@v1.2.0    # release GitHub
vigie plugin install github.com/jane/vigie-argo           # dernière release
vigie plugin install github.com/jane/plugins/argo@v1.2.0  # un plugin d'un dépôt qui en contient plusieurs
vigie plugin install oci://ghcr.io/jane/vigie-argo:1.2.0  # artefact OCI
vigie plugin install ./mon-plugin                         # répertoire local (copié)
vigie plugin install ./mon-plugin --dev                   # développement : lié, rechargé à chaud
```

L'installation se déroule toujours dans cet ordre, et **rien n'est écrit avant votre accord** :

1. **Téléchargement** dans un répertoire temporaire, en HTTPS uniquement (redirections comprises), avec des délais et des tailles maximales.
2. **Vérification de la signature** (Sigstore, cosign keyless), puis des sommes SHA-256. Une signature présente mais invalide fait **toujours** échouer l'installation.
3. **Extraction sécurisée** : fichiers et répertoires uniquement (liens symboliques, liens physiques et fichiers spéciaux refusés), pas de chemin absolu ni de `..`, droits réduits à `0600`/`0700`, limites de taille et de nombre de fichiers. Rien de ce qui est téléchargé n'est exécuté pendant l'installation.
4. **Contrôle du manifeste** : schéma, compatibilité avec votre version de Vigie, présence d'un binaire pour votre système et votre architecture (un module WASM convient à tous), version égale au tag de la release.
5. **Écran de consentement** (ci-dessous). Vous acceptez ou rien ne se passe.
6. Installation dans `$XDG_DATA_HOME/vigie/plugins/<nom>/<version>/` et enregistrement dans `plugins.lock`.

| Option | Rôle |
|---|---|
| `--dev` | Répertoire local **lié** (pas copié) : Vigie lance le binaire de votre répertoire et prend en compte ses reconstructions. Toujours non signé. |
| `--signer github.com/owner/repo` | Dépôt dont le workflow de release doit avoir signé le plugin, quand il ne se déduit pas de la source (registre OCI autre que `ghcr.io`, ou publication depuis un autre dépôt). |
| `--yes`, `--allow <perm>` | Consentement non interactif, pour la CI (voir plus bas). |

Les releases GitHub sont lues par l'API publique, sans authentification. Définissez `GITHUB_TOKEN` pour relever la limite de requêtes ou accéder à un dépôt privé : le token n'est envoyé qu'à l'API GitHub, jamais journalisé.

Les registres OCI sont lus anonymement (flux de jeton *bearer* standard) : seuls les artefacts publics sont pris en charge pour l'instant.

## Consentement et permissions

Avant d'installer, Vigie affiche :

- le nom, la version, la description, l'auteur, la page d'accueil, la licence et la source ;
- **la signature** : l'identité vérifiée du signataire (le workflow GitHub Actions qui a publié la release), ou un **avertissement en évidence** si le plugin n'est pas signé ;
- **les permissions groupées par risque**, du plus dangereux au moins risqué, chacune expliquée en une ligne ;
- le résumé des contributions (colonnes, actions dont celles qui écrivent dans le cluster, commandes, vues…) ;
- le rappel des limites ci-dessous.

Un plugin signé se valide par `y`. Un plugin **non signé** exige de **taper son nom** : une confirmation renforcée, pour qu'on ne l'installe pas par réflexe.

| Risque | Permissions | Pourquoi |
|---|---|---|
| **Dangereux** | `kubeconfig` | Le plugin reçoit `KUBECONFIG` et parle directement à l'API : il contourne tout le contrôle de Vigie. |
| | `k8s:secrets` | Valeurs des Secrets en clair (jamais accordé implicitement, même avec `k8s:read:*`). |
| | `k8s:secrets:type=<type>` | Valeurs en clair des seuls Secrets de ce type, par exemple `helm.sh/release.v1`. |
| | `k8s:exec` | Exécuter des commandes dans les pods. |
| | `k8s:write:*` | Créer, modifier, supprimer **n'importe quelle** ressource. |
| | `fs:write:<chemin>` | Écrire des fichiers : écrire un profil de shell ou un kubeconfig suffit pour élever ses droits. |
| **Élevé** | `k8s:write:<ressource>` | Écritures sur un type de ressource, toujours via aperçu, confirmation et audit. |
| | `k8s:read:*` | Lire tous les types de ressources (valeurs de Secrets toujours masquées). |
| | `network:<url>` | Accès réseau vers ces destinations. |
| | `k8s:logs` | Lire les journaux des conteneurs : ils contiennent souvent des données des utilisateurs. |
| | `k8s:proxy:<pods ou services>:<port>` | Requêtes GET vers ce port des pods (ou des services), à travers l'API Kubernetes et avec vos droits. |
| **Moyen** | `k8s:read:secrets` | Lister les Secrets (valeurs masquées sans `k8s:secrets`). |
| | `fs:read:<chemin>`, `clipboard` | Lire des fichiers, écrire dans le presse-papiers. |
| **Faible** | `k8s:read:<ressource>` | Lire un type de ressource via Vigie. |
| | `ui:notify`, `ui:confirm` | Afficher une notification, demander une confirmation. |

**Mise à jour.** Si une nouvelle version demande des permissions supplémentaires, Vigie n'affiche **que les nouvelles** et redemande votre accord. Sans nouvelle permission, la mise à jour se fait sans question.

**Consentement non interactif (CI).** `--yes` n'accepte qu'un plugin **signé** dont **toutes** les permissions sont listées par `--allow` (ou déjà accordées pour cette version exacte dans `plugins.lock`, voir plus bas). Un plugin non signé, ou une permission imprévue, fait échouer la commande : une CI ne doit pas accepter en silence ce qu'un humain n'a pas vu.

```sh
vigie plugin install github.com/jane/vigie-argo@v1.2.0 --yes \
  --allow k8s:read:applications.argoproj.io,ui:notify
```

## Ce que Vigie ne garantit pas

**À lire avant d'installer un plugin.**

- **Seuls les plugins WASM (T3) sont réellement isolés.** `vigie plugin info` et l'écran de consentement indiquent le type. Un module WASM n'a ni processus, ni socket, ni accès à votre disque ou à vos variables d'environnement. Ses requêtes HTTP passent par Vigie, limitées aux URL de ses permissions `network:`, et il ne voit que les répertoires de ses permissions `fs:`.
- L'isolation ne juge pas les permissions que **vous** accordez : un plugin WASM autorisé à lire vos Secrets et à joindre une URL peut les y envoyer.
- Les plugins T1 et T2 sont des **processus lancés avec vos droits d'utilisateur. Ils ne sont pas isolés.** Vigie ne leur transmet ni `KUBECONFIG` ni token (environnement filtré), mais un plugin malveillant peut lire `~/.kube/config` sur le disque, vos clés SSH, et parler au réseau.
- Les permissions encadrent ce que le plugin **demande à Vigie** de faire : chaque appel est vérifié contre les permissions accordées, puis votre RBAC réel s'applique, et les écritures passent par l'aperçu, la confirmation et l'audit. Elles n'encadrent **pas** ce que le processus fait de lui-même : `network:` et `fs:` ne sont appliquées qu'aux plugins WASM.
- Pour T1/T2, **le contrôle repose sur la confiance** : la signature dit qui a publié le plugin, les permissions disent ce qu'il prétend faire.

En pratique : traitez un plugin comme n'importe quel programme que vous installez. Préférez les plugins signés, et `plugins.requireSigned: true` dans `config.yaml` pour refuser les autres.

## Chercher un plugin

```sh
vigie plugin search argo                                          # GitHub, topic vigie-plugin
vigie plugin search --index https://example.com/vigie/index.yaml  # index de votre équipe
```

Pour chaque résultat, Vigie vérifie la signature de la dernière release, comme à l'installation : `yes`, `no`, `INVALID` (l'installation serait refusée) ou `?` (non vérifiable, la raison est donnée). `yes` dit que la release a été construite par un workflow de ce dépôt, **pas que le plugin est sûr** : n'importe qui peut utiliser ce topic.

Un index d'équipe est un fichier YAML, local ou en HTTPS. Avec `plugins.index` dans `config.yaml`, `search` l'utilise par défaut (`--github` pour chercher quand même sur GitHub) :

```yaml
plugins:
  - source: github.com/acme/vigie-plugins/argo
    description: État de synchro Argo CD
  - source: oci://registry.acme.example/vigie/cost:1.4.0
    description: Coûts par namespace
    signer: github.com/acme/ci      # facultatif, comme --signer
```

## Gérer les plugins installés

```sh
vigie plugin list                 # nom, version, état, signé, nombre de permissions, source
vigie plugin info argo-sync       # manifeste, permissions par risque, entrée du lock, état détaillé
vigie plugin disable argo-sync    # garder installé sans le charger
vigie plugin enable argo-sync
vigie plugin update argo-sync     # dernière release ; --version 1.3.0 pour une version précise
vigie plugin update --all
vigie plugin grant argo-sync      # redonner son accord (nouvelles permissions, fichiers modifiés)
vigie plugin sync                 # installer ce que liste plugins.lock (équipes)
vigie plugin remove argo-sync     # fichiers, données privées et entrée du lock
```

États affichés par `list` et `info` :

| État | Signification | Que faire |
|---|---|---|
| `enabled` / `disabled` | Tout est en ordre ; chargé ou non. `disabled (config)` : listé dans `plugins.disabled`. | — |
| `needs grant` | Jamais accordé, ou le manifeste demande des permissions que vous n'avez pas accordées. Non chargé. | `vigie plugin grant <nom>` |
| `hash mismatch` | Le manifeste ou le binaire a changé **sans mise à jour officielle**. Désactivé. | Si vous n'avez rien modifié : `remove` puis `install`. Sinon `grant` (confirmation renforcée ; la signature enregistrée ne s'applique plus). |
| `invalid` | Manifeste absent ou invalide, incompatible avec cette version de Vigie, ou listé dans `plugins.lock` sans être installé ici. | Voir le détail affiché. |
| `missing binary` | Pas de binaire pour votre système/architecture, ou binaire non exécutable. | Installer une version qui fournit votre plateforme ; en dev, `make build`. |

En mode `--dev`, les reconstructions du binaire ne sont pas un changement suspect (pas de contrôle de hash), mais une nouvelle permission dans le manifeste demande toujours `grant`. `update` ne s'applique pas à un plugin lié ; `remove` ne supprime jamais votre répertoire.

Une mise à jour est refusée si :

- la version installée était signée et la nouvelle ne l'est pas, ou n'est pas signée par le même dépôt ;
- la même version a été republiée avec un contenu différent (hashes différents de `plugins.lock`) ;
- l'archive contient un autre plugin que celui installé.

Sans `--version`, `update` ne revient jamais à une version antérieure.

La vue « Plugins » de la TUI montre les mêmes informations.

## Le fichier plugins.lock (équipes)

`plugins.lock` vit à côté de `config.yaml` (`$XDG_CONFIG_HOME/vigie/plugins.lock`, ou `~/.config/vigie/plugins.lock` sur macOS quand votre configuration est là). Pour chaque plugin, il enregistre la source, la version, le **SHA-256 du manifeste et du binaire**, les permissions accordées, l'état activé, la signature vérifiée et la date d'installation :

```yaml
version: 1
plugins:
  argo-sync:
    version: 1.2.0
    source: github.com/jane/vigie-argo@v1.2.0
    manifestSha256: 3f1c…
    binarySha256: 9a07…
    platform: darwin/arm64      # absent pour un module WASM
    releaseSha256: 51bd…        # la même sur tous les systèmes
    granted:
      - k8s:read:applications.argoproj.io
    enabled: true
    signed: true
    signedBy: https://github.com/jane/vigie-argo/.github/workflows/release.yml@refs/tags/v1.2.0
    installedAt: 2026-12-06T10:00:00Z
```

Le fichier est trié et stable (plugins par nom, permissions triées) : il se relit et se commite. Pour partager le même jeu de plugins dans une équipe :

1. Une personne installe les plugins et commite son `plugins.lock` dans le dépôt de l'équipe.
2. Chacun lance `vigie plugin sync chemin/vers/plugins.lock` (sans argument : son propre `plugins.lock`).

`sync` installe ce qui manque et remplace les versions différentes. Chaque plugin passe par les mêmes contrôles qu'avec `install`, et son contenu doit correspondre aux empreintes du lock, **même si le lock a été écrit sur un autre système**. Les permissions inscrites dans le lock sont l'accord de son auteur, pas le vôtre :

- chaque nouveau plugin vous est présenté pour accord ;
- pour un plugin déjà installé depuis le même dépôt, seules les nouvelles permissions sont demandées ;
- un plugin signé n'est jamais remplacé par un plugin non signé.

En CI, `--yes` accepte les plugins **signés** dont les permissions figurent dans le lock ou dans `--allow`. `vigie plugin sync --help` décrit les autres options.

Une entrée `--dev` ou installée depuis un répertoire ne se partage pas : elle pointe vers un chemin de votre machine.

Le fichier est écrit de façon atomique (`0600`, répertoire `0700`) et protégé par un verrou contre deux processus Vigie concurrents. S'il est illisible (YAML invalide, version de format inconnue), **aucun plugin n'est chargé** et le message indique le fichier et le problème : corrigez-le ou supprimez-le.

## Signatures : ce qui est vérifié

Vigie vérifie les plugins comme on vérifie Vigie lui-même ([security-model.md](security-model.md#vérifier-une-release), ADR 0005) : signature **cosign keyless** (Sigstore), sans clé à gérer.

- **Racine de confiance** : celle de l'instance publique Sigstore, obtenue par TUF (ancre embarquée dans Vigie, cache dans `$XDG_CACHE_HOME/vigie/sigstore-tuf`). Elle n'est téléchargée que lorsqu'il y a une signature à vérifier.
- **Exigences** : certificat Fulcio valide avec SCT d'un journal CT de confiance, entrée dans le journal de transparence Rekor, horodatage vérifié.
- **Émetteur** : exactement `https://token.actions.githubusercontent.com` (GitHub Actions).
- **Identité** : un workflow **du dépôt source**, lancé **pour le tag de la release** :

  ```
  ^https://github\.com/<owner>/<repo>/\.github/workflows/<fichier>.ya?ml@refs/tags/v?<version>$
  ```

  N'importe quel fichier de workflow du dépôt est accepté ; `owner/repo` est comparé sans tenir compte de la casse, le reste exactement. Une signature faite depuis une branche, une pull request, un fork ou un autre dépôt est refusée.
- **Source → dépôt attendu** : `github.com/owner/repo@tag` → `owner/repo` ; `github.com/owner/repo/plugin@vX.Y.Z` → `owner/repo`, au tag `plugin/vX.Y.Z` (la release d'un autre plugin du même dépôt est refusée) ; `oci://ghcr.io/owner/repo[/…]:tag` → `owner/repo` ; autre registre OCI → `--signer` obligatoire si l'artefact est signé. Avec `--signer`, n'importe quel tag du dépôt indiqué est accepté. À la mise à jour, le dépôt du signataire précédent est exigé.

| Situation | Résultat |
|---|---|
| Signature valide, identité attendue | Installation proposée, signataire affiché. |
| Pas de signature | Avertissement, confirmation renforcée ; **refusé** si `plugins.requireSigned: true`. |
| Signature présente mais invalide (autre identité, autre tag, contenu modifié) | **Toujours refusé.** |
| Racine de confiance inaccessible (hors ligne) | Refusé, avec un message expliquant comment vérifier hors ligne. |

**Hors ligne / réseau isolé.** Vigie utilise le cache TUF tant qu'il est valide. Sinon, pointez `VIGIE_SIGSTORE_TRUSTED_ROOT` vers un `trusted_root.json` (par exemple produit par `cosign trusted-root create`, ou celui du dépôt `sigstore/root-signing`) : il remplace TUF.

**Pour les plugins.** La même racine de confiance sert aux plugins qui vérifient des signatures (`supplychain` pour les images) : `sigstore/verify` ([protocole §12.14](plugin-protocol.md#1214-sigstoreverify), `ctx.Host().SigstoreVerify` dans le SDK) vérifie un bundle comme `cosign verify` par défaut et rend le certificat, sans permission. Un plugin n'a pas à embarquer la bibliothèque Sigstore, qui multiplierait la taille de son module (et sa mémoire) par cinq.

## Écrire un plugin

Un plugin T2 ou T3 est un programme qui parle JSON-RPC sur stdin/stdout. Le SDK Go (`github.com/theo-mrn/vigie/pkg/sdk`) cache le protocole ; d'autres langages peuvent l'implémenter à partir de [plugin-protocol.md](plugin-protocol.md).

```sh
vigie plugin new argo-helper --module github.com/jane/vigie-argo-helper
cd argo-helper
go mod tidy
make test     # tests contre le faux hôte, sans cluster
make dev      # construit puis lie dans votre Vigie : vigie plugin install . --dev
```

**`--runtime wasm`** génère un plugin isolé (T3). Le code est le même ; seule la compilation change (`GOOS=wasip1 GOARCH=wasm`), et un seul fichier sert tous les systèmes. C'est le choix à faire par défaut, sauf si le plugin doit lancer un programme ou ouvrir des connexions autres que HTTP. Pour HTTP, demandez `network:<url>` et utilisez `sdkhttp` :

```go
client := sdkhttp.Client(ctx.Host())
resp, err := client.Get("https://pricing.example.com/v1/prices")
```

`sdkhttp` donne un `*http.Client` à une bibliothèque qui en attend un, mais `net/http` et `crypto/tls` doublent la taille d'un petit module, et Vigie garde en mémoire environ six fois la taille du code WASM en code machine. Pour quelques requêtes, appelez directement `ctx.Host().Fetch` ; pour vérifier une signature Sigstore, `ctx.Host().SigstoreVerify`. `supplychain` fait les deux.

Le squelette contient :

| Fichier | Rôle |
|---|---|
| `vigie-plugin.yaml` | Manifeste : identité, permissions, contributions ([schéma](plugin-manifest.schema.json)). |
| `plugin.go`, `main.go` | Une colonne et une commande avec le SDK. |
| `plugin_test.go` | Tests avec `sdktest`, le faux hôte : il parle le vrai protocole et applique le manifeste et les permissions. |
| `Makefile` | `build`, `test`, `lint`, `dev`, `release-snapshot`. |
| `.goreleaser.yml`, `.github/workflows/release.yml` | Release signée au format attendu (ci-dessous). |

L'essentiel du SDK :

```go
p := sdk.New("argo-helper", sdk.WithVersion("0.1.0"))
p.Column("argo.sync", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
    cells := map[string]sdk.Cell{}
    for _, o := range objs {
        s := o.Field("status.sync.status")
        cells[o.UID] = sdk.Cell{Text: s, Health: sdk.HealthOK}
    }
    return cells, nil
})
p.Action("argo.rollback", sdk.ActionFuncs{Preview: preview, Run: run})
p.Serve()
```

Et ses tests :

```go
h := sdktest.New(t, newPlugin(), sdktest.Options{Manifest: sdktest.LoadManifest(t, "vigie-plugin.yaml")})
cells, err := h.ComputeColumn("argo.sync", "applications.argoproj.io", app)
```

Exemples simples dans [`examples/plugins/`](../examples/plugins) : une colonne (`argo-sync`), des actions dont une écriture (`ops-actions`), une règle de sécurité (`company-policy`).

Ce qu'un plugin peut ajouter au-delà des colonnes, actions et commandes :

- **`views`** : une vue complète (`:helm`). Une action ou un onglet de détail qui déclare `views: [helm.releases]` s'applique aux lignes de cette vue (`p.RowTab`, et `t.Rows` dans une action).
- **`problemDetectors`** : des entrées dans le tiroir des problèmes (`p.ProblemDetector`), recalculées au plus toutes les 30 s.
- **`fields`** sur une colonne ou une règle (`fields: [metadata.labels]`) : Vigie n'envoie que ces champs des objets. Sur un gros cluster, c'est la différence entre envoyer le nom de 10 000 pods et les pods entiers ; déclarez-les dès que la colonne ou la règle lit peu de chose. `K8sList` accepte la même option (`sdk.ListOptions{Fields: …}`).
- **`activation.kinds`** au niveau du manifeste (`activation: {kinds: [clusters.postgresql.cnpg.io]}`) : sur un cluster qui ne sert aucun de ces types, Vigie ne demande au plugin ni colonne, ni finding, ni problème, et ne le démarre donc pas pour ce cluster. Vues, commandes, actions et onglets restent disponibles. Un plugin dédié à un opérateur devrait toujours le déclarer : un module WASM occupe plusieurs dizaines de Mo une fois démarré.
- **`activation.onDemand: true`** : à déclarer par tout plugin qui ne garde en mémoire rien de long à retrouver. Vigie l'arrête une seconde après un appel de fond (détecteurs de problèmes, findings, segments de statut), dix secondes après un calcul de colonne et deux minutes après tout autre appel. Ce qu'il répond en tâche de fond est relu toutes les 2 min au plus, et ces plugins sont interrogés l'un après l'autre : un seul occupe la mémoire à la fois. Un plugin qui a un état peut le déclarer aussi : il le garde avec `Storage()` (comme `cost` et `supplychain`), ou garde un watch ouvert tant qu'il doit rester (comme `runtime` quand il y a des capteurs).

Conseils :

- Demandez le **minimum** de permissions : l'utilisateur les voit avant d'installer, et toute permission ajoutée plus tard lui sera redemandée.
- Pour lire des Secrets, préférez `k8s:secrets:type=<type>` à `k8s:secrets`.
- Les types de ressources s'écrivent avec l'ID moteur `ressource[.groupe]` (`pods`, `deployments.apps`, `applications.argoproj.io`).
- Ne renvoyez jamais de séquences ANSI : texte et attributs sémantiques (`Health`, `Emphasis`…), Vigie applique le thème.
- Un module WASM n'a qu'un fil d'exécution : une boucle longue sur des milliers d'objets fait attendre les autres hooks du plugin. Laissez-les passer de temps en temps (un `time.Sleep(time.Microsecond)` toutes les quelques dizaines d'objets), et gardez les lectures lourdes en arrière-plan, dans un cache que les hooks lisent.

## Publier un plugin

### Releases GitHub (recommandé)

Une release doit contenir :

| Asset | Contenu |
|---|---|
| `<nom>_<version>_wasm.tar.gz` | Plugin WASM : `vigie-plugin.yaml` et le module. Sert tous les systèmes. |
| `<nom>_<version>_<os>_<arch>.tar.gz` | `vigie-plugin.yaml` et les binaires, au chemin indiqué par le manifeste (`bin/<nom>`). Un `.zip` est aussi accepté. Un seul asset par plateforme. |
| `checksums.txt` | SHA-256 de chaque archive (format `sha256sum`). |
| `checksums.txt.sigstore.json` | Bundle Sigstore de la signature cosign keyless de `checksums.txt`. |

Le tag est `v<version>` et la `version` du manifeste doit lui être égale (sinon l'installation est refusée). Le `.goreleaser.yml` et le workflow générés par `vigie plugin new` produisent exactement ce format : poussez un tag, c'est publié et signé.

```sh
git tag v0.1.0 && git push origin v0.1.0
```

**Plusieurs plugins dans un dépôt.** Chaque plugin a ses releases, au tag `<plugin>/v<version>`, et s'installe avec `github.com/owner/repo/<plugin>`. Le nom dans le tag doit être celui du manifeste.

Le workflow doit vivre **dans le dépôt du plugin** et tourner sur le tag (`on: push: tags`), avec `permissions: id-token: write`. Une signature faite par un workflow réutilisable d'un autre dépôt porte l'identité de cet autre dépôt : elle sera refusée (sauf `--signer`).

Vérification manuelle, identique à celle de Vigie :

```sh
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/jane/vigie-argo/\.github/workflows/.+@refs/tags/v1\.2\.0$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com checksums.txt
sha256sum --ignore-missing -c checksums.txt
```

### Registre OCI

Un plugin OCI est **un manifeste d'image OCI unique** (pas un index) :

| Élément | Valeur |
|---|---|
| `artifactType` (ou type du config) | `application/vnd.vigie.plugin.v1+json` (config : `application/vnd.vigie.plugin.config.v1+json` ou config vide) |
| Couches | `application/vnd.vigie.plugin.layer.v1.tar+gzip`, une par plateforme, même contenu que l'archive GitHub |
| Plateforme d'une couche | annotation `vigie.dev/platform: <os>/<arch>` (`wasm` pour un module WASM), ou à défaut `org.opencontainers.image.title` se terminant par `_<os>_<arch>.tar.gz` ou `_wasm.tar.gz` |
| Signature | cosign v3 (bundle Sigstore attaché comme *referrer*, type `application/vnd.dev.sigstore.bundle.v0.3+json`), sur le **digest** du manifeste |

Avec `oras` et `cosign` (dans le workflow de release, `id-token: write`) :

```sh
oras push ghcr.io/jane/vigie-argo:1.2.0 --artifact-type application/vnd.vigie.plugin.v1+json \
  vigie-argo_1.2.0_linux_amd64.tar.gz:application/vnd.vigie.plugin.layer.v1.tar+gzip \
  vigie-argo_1.2.0_darwin_arm64.tar.gz:application/vnd.vigie.plugin.layer.v1.tar+gzip
cosign sign --yes ghcr.io/jane/vigie-argo@sha256:<digest>
```

Vigie récupère les signatures par l'API *referrers*, ou à défaut par le tag `sha256-<digest>`. L'ancien format de signature cosign (tag `.sig`) n'est pas lu : un artefact signé uniquement ainsi apparaît non signé. Chaque couche est vérifiée contre son digest, et le digest du manifeste couvre toutes les couches.

### Se faire connaître

Pas de place de marché centralisée : ajoutez le topic GitHub `vigie-plugin` à votre dépôt, `vigie plugin search` le trouvera.

## Dépannage

| Message | Cause et solution |
|---|---|
| `GitHub API rate limit exceeded` | Limite de l'API anonyme : `export GITHUB_TOKEN=…` (aucun droit nécessaire pour un dépôt public). |
| `release vX not found` | Tag inexistant, release en brouillon, ou dépôt privé sans `GITHUB_TOKEN`. |
| `no asset for <os>/<arch>` | La release ne fournit pas votre plateforme ; la liste des assets disponibles est affichée. |
| `holds several plugins` | Précisez lequel : `github.com/owner/repo/<plugin>`. |
| `checksum mismatch` | L'archive téléchargée ne correspond pas à `checksums.txt` : ne passez pas outre, signalez-le à l'auteur. |
| `invalid signature: plugin refused` | Signature d'une autre identité, d'un autre tag, ou contenu modifié. Le détail donne l'identité attendue. |
| `cannot obtain the Sigstore trusted root (offline or air-gapped?)` | Pas d'accès à `tuf-repo-cdn.sigstore.dev` ni de cache valide : voir « Hors ligne » plus haut. |
| `expected signer cannot be derived from the source` | Artefact OCI signé hors `ghcr.io` : ajoutez `--signer github.com/owner/repo`. |
| `unsigned plugin refused (plugins.requireSigned is true)` | Votre configuration refuse les plugins non signés, `--dev` compris. |
| `does not match the hashes pinned in plugins.lock` | Le plugin téléchargé diffère de celui que votre équipe a épinglé pour cette version. |
| `re-published with different content` | La même version a été republiée avec d'autres fichiers : demandez une nouvelle version à l'auteur. |
| `another Vigie process is changing the plugins` | Un autre `vigie plugin …` est en cours ; réessayez. |
| `unsafe archive: …` | L'archive contient un chemin dangereux, un lien ou dépasse les limites : elle est refusée en entier. |
| État `missing binary` en dev | `make build` n'a pas été lancé, ou le binaire n'est pas exécutable. |
| État `invalid: requires Vigie >=X` | Mettez Vigie à jour. Les builds de développement de Vigie acceptent toute contrainte (avec un avertissement dans le journal). |
