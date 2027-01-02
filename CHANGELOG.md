# Changelog

Toutes les évolutions notables de Vigie sont consignées ici. Le format suit [Keep a Changelog](https://keepachangelog.com/fr/1.1.0/) et le projet suit le [versionnage sémantique](https://semver.org/lang/fr/). Les notes de chaque release GitHub sont générées par GoReleaser à partir des [Conventional Commits](https://www.conventionalcommits.org/fr/).

## [Unreleased]

### Ajouté

- **Recherche** : `:find` / `Ctrl+F` cherche un nom, une image, une IP ou une clé dans tout le cache, sans appel à l'API. Dans les logs, le filtre reste sur `&` seul.
- **Références** : l'onglet « Used by » montre qui utilise un objet, et l'aperçu d'un delete dit ce qui en dépend.
- **Interventions** : conteneur de debug éphémère et pod de debug sur un nœud, copie de fichiers depuis ou vers un pod, rollback avec diff de révision, pause et reprise d'un rollout. L'aperçu d'un drain signale les PDB bloquants.
- **Port-forward** : profils nommés par contexte, reconnexion automatique.
- **Logs** : coloration des lignes JSON, filtre par champ (`level=error status>=500`), events Kubernetes intercalés, export vers un fichier.
- **Incident bundle** : rapport Markdown ou `.tar.gz` sur un objet, sans valeur de Secret.
- **HPA, PDB, VPA** : affichage dédié, et alertes dans le tiroir des problèmes (HPA au maximum, PDB sans interruption possible).
- **Exposition réseau** : onglet « Exposure » (d'Internet au pod, Gateway API comprise) avec l'effet des NetworkPolicies.
- **Contrôle d'admission** : affichage dédié des webhooks et des ValidatingAdmissionPolicies, règles `VIG-ADM-*`, et alerte critique quand un webhook bloquant n'a plus d'endpoint prêt.
- **Chemins d'attaque RBAC** (`VIG-PATH-*`) et **combinaisons toxiques** (`VIG-TOX-001`) : un workload exposé qui cumule un autre risque grave passe en tête de `:security`.
- **Règles de sécurité en CEL** : vos propres règles, dans la config ou dans des fichiers partagés.
- **`vigie security`** : audit d'un cluster ou de manifests (`-f`, entrée standard), sorties table, JSON, SARIF et Markdown, `--fail-on` et baseline pour la CI.
- **Impersonation** : `--as`, `--as-group` ou la palette, toujours en lecture seule.
- **Watchdog** : jusqu'à 5 contextes épinglés, surveillés en arrière-plan, avec une alerte quand l'un passe au rouge.
- **Comparaison de contextes** : `:diff` montre ce qui change entre deux clusters, pour un objet ou tout un namespace.
- **Par application** : trois vues, sur la touche `a` (ou `:apps`, `:timeline`, `:flow`). Une carte par application avec la dernière ligne avant le crash, une frise des pannes, rollouts et redémarrages (1 h, 6 h, 24 h), et le schéma des entrées jusqu'aux bases. L'historique est gardé en mémoire depuis le lancement.
- **Ressources personnalisées** : les colonnes et les onglets du plugin qui les gère passent en premier, et l'écran s'ouvre dessus (CloudNativePG, Argo CD, Flux…). Une liste vide indique dans quels namespaces se trouvent les objets.
- **Colonnes des plugins** : quand un plugin tarde à répondre, la colonne garde sa dernière valeur et Vigie réessaie de lui-même, au lieu de rester sur `?`.
- **Largeur des colonnes** : les cellules qui contiennent une durée (« Synced · 12m ») sont mesurées sur le texte affiché, et ne sont plus coupées sans raison.
- **Plugins lents** : une liste de plugin déjà affichée reste à l'écran quand le plugin tarde, avec un avertissement, au lieu d'être remplacée par une erreur. Un plugin proche de sa limite de mémoire en récupère avant de s'arrêter.
- **Volumes sur le disque du nœud** (`local-path`, `hostPath`) : un disque plein est signalé une fois, pour le nœud, et non plus pour chaque PVC.
- **Plugins WASM (T3)** : exécutés dans un bac à sable réel (`wazero`), sans disque, réseau ni environnement hors de leurs permissions ; HTTP par l'hôte (`net/fetch`, `sdkhttp`) ; un seul fichier pour tous les systèmes. `vigie plugin new --runtime wasm` en génère un.
- **Plugins, protocole** : `k8s:secrets:type=<type>` pour ne démasquer qu'un type de Secret, `problems/detect` pour alimenter le tiroir des problèmes, actions et onglets sur les lignes des vues de plugins.
- **Plugins, écritures** : une action de plugin qui change plusieurs objets se confirme une seule fois, sur le diff de chacun ; toute écriture qui diffère de l'aperçu redemande confirmation. Nouvelles options : lecture directe de l'API server (`live`), écriture du statut (`subresource`), liste sans le contenu (`metadataOnly`).
- **Plugins, protocole (suite)** : réglages des plugins dans `config.yaml` (`plugins.settings`), logs d'un conteneur (`k8s/logs`), GET vers un pod ou un service par l'API server (`k8s/proxy`), objets réduits aux champs utiles (`fields`, sur `k8s/list`, les colonnes et les règles), onglets de détail rafraîchis tant qu'ils sont affichés (`refreshSeconds`).
- **Plugins à la demande** : un plugin qui déclare `activation.onDemand` s'arrête entre deux usages. Les plugins se réveillent l'un après l'autre.
- **Kit d'équipe** (`examples/team/`) : `config.yaml` modèle (production protégée, staging en lecture seule, registres autorisés, plugins signés obligatoires) et marche à suivre pour épingler les plugins de l'équipe dans un `plugins.lock`. `vigie config validate` vérifie aussi les fichiers de `security.ruleFiles`.
- **Grande échelle** : beaucoup moins de mémoire (249 Mo au lieu de 373 à 5 000 pods, 447 au lieu de 740 à 10 000). Les pods d'un même contrôleur partagent leurs champs identiques, les findings partagent leurs textes, et le ramasse-miettes garde moins de marge (`GOGC=50` par défaut). `test/scale` simule un cluster de milliers de pods pour mesurer.
- **Plugins en équipe** : `vigie plugin sync` installe et vérifie les plugins d'un `plugins.lock` partagé, quel que soit le système ; `vigie plugin search` cherche sur GitHub ou dans l'index de l'équipe (`plugins.index`) avec l'état des signatures ; un dépôt peut contenir plusieurs plugins.
- **SDK** : `github.com/theo-mrn/vigie/pkg/sdk` est un module Go à part, versionné par les tags `pkg/sdk/vX.Y.Z`.

### Corrigé

- Plugins, sous Windows : l'écriture de `plugins.lock` n'échoue plus (« Access is denied ») quand un autre Vigie lit le fichier au même moment.

### Sécurité

- Go 1.26.12 et `golang.org/x/net` v0.64.0 : corrige GO-2026-7052, GO-2026-7051, GO-2026-7049, GO-2026-7039 et GO-2026-7037.

### Retiré

- **Barre latérale** : la liste prend toute la largeur, la navigation passe par `:` et `Ctrl+K`. Les touches `b` et `B` sont libres ; retirez `sidebar` et `sidebarToggle` de `keymap` si vous les aviez changées.

## [0.1.1] - 2026-12-08

### Corrigé

- Contextes authentifiés par `auth-provider: oidc` dans le kubeconfig : ils échouaient avec `no Auth Provider found for name "oidc"`.
- Plugins : un crash n'est enregistré qu'une fois sa trace lue sur stderr.
- Release : le cask Homebrew n'est plus publié tant que le tap n'est pas configuré ; la v0.1.0 avait échoué dessus, sans provenance SLSA.

## [0.1.0] - 2026-12-08

Première version publique.

### Ajouté

- **Navigation** : cache local alimenté par des watch (aucune navigation n'attend le réseau), table virtualisée, sélection qui suit l'UID, tri par colonne, filtre flou et filtre par label (`l:app=api`), sélection multiple, mode wide, pile de navigation (Deployment → Pods → Conteneurs) avec fil d'Ariane.
- **Palette `Ctrl+K` / `:`** : vues, namespaces, contextes, actions applicables, commandes globales ; compatibilité k9s (`:po`, `:deploy`, `:ns`) ; historique.
- **Ressources** : Pods, Deployments, StatefulSets, DaemonSets, ReplicaSets, Jobs, CronJobs, Services, Ingress, Endpoints, NetworkPolicies, ConfigMaps, Secrets (masqués), PVC, PV, StorageClasses, Nodes, Namespaces, Events, ServiceAccounts, RBAC, CRD (via `additionalPrinterColumns`).
- **Panneau de détail** : détails structurés, YAML coloré, describe, events, logs, onglet sécurité.
- **Actions** : delete (et force delete), scale, rollout restart, edit (`$EDITOR` + diff + server-side apply), shell, port-forward, cordon/uncordon/drain, déclenchement de CronJob, copie du nom / du YAML. Toutes passent par un circuit unique : aperçu, confirmation, audit.
- **Garde-fous** : mode lecture seule (`--readonly` ou par contexte), contextes protégés (config ou label `env=prod`) avec bandeau rouge et confirmation en retapant le nom, aucune action destructrice en lot sur un contexte protégé, journal d'audit JSONL local avec rotation, vue « Audit log ».
- **Logs** : multi-pods, suivi en direct, pause, recherche, filtre regex, conteneur précédent, horodatages, préfixes, copie.
- **Secrets** : valeurs jamais mises en cache, jamais journalisées ; révélation explicite (`R`) re-masquée après 30 s ; copie journalisée et presse-papiers vidé après 30 s.
- **Sécurité** : moteur de posture local (règles `VIG-POD-*`, `VIG-PSS-*`, `VIG-IMG-*`, `VIG-NET-*`), analyse RBAC (« mes droits », who-can, vue d'un sujet, permissions dangereuses `VIG-RBAC-*`), vulnérabilités des images via Trivy CLI ou Trivy Operator (`VIG-CVE-001`), badges dans les listes, vue « Security overview ».
- **Monitoring du cluster** : vue `:cluster` avec l'évolution du CPU, de la mémoire et du disque du cluster et de chaque nœud, et les PVC les plus pleins. L'historique est gardé en mémoire depuis le lancement (2 h au plus). Les saturations (nœud ou PVC) sont signalées dans le tiroir des problèmes.
- **Plusieurs kubeconfigs** : sans `--kubeconfig` ni `$KUBECONFIG`, Vigie lit `~/.kube/config` et les autres kubeconfigs de `~/.kube` (`*config`, `*.yaml`, `configs/`, `config.d/`…). Chaque fichier reste isolé, et un nom déjà pris devient `<nom>@<fichier>`. Le sélecteur de contexte affiche le fichier d'origine. Réglable par `kubeconfig.discover` et `kubeconfig.paths`.
- **Démarrage sans cluster joignable** : si le contexte courant ne répond pas, l'interface s'ouvre quand même sur l'écran de choix du contexte.
- **Installation locale** : `make install` (dans `~/.local/bin`) ; `vigie .` équivaut à `vigie`.
- **Plugins T1** : commandes externes déclarées dans `config.yaml`, arguments passés en tableau (jamais via un shell), environnement filtré (`KUBECONFIG`, `KUBERNETES_SERVICE_*`).
- **Configuration** : `config.yaml` validé strictement (erreurs avec ligne et clé), rechargé à chaud ; politiques par contexte avec motifs glob ; keymap et alias configurables ; thèmes sombre (« graphite »), clair, contraste élevé.
- **CLI** : `vigie config init|path|validate|view`, `vigie version` (version, commit, date, version de client-go, plateforme).
- **Distribution** : binaires Linux/macOS/Windows (amd64, arm64) statiques et reproductibles, archives, paquets `.deb`/`.rpm`, image OCI distroless nonroot, cask Homebrew, script `install.sh` (Linux, macOS ; sans root, SHA-256 toujours vérifié, signature cosign si disponible), SBOM CycloneDX, signatures cosign keyless, provenance SLSA niveau 3.
- **Qualité** : tests unitaires et golden files de la TUI, tests d'intégration et de bout en bout sur kind, CI multi-OS avec `-race`, golangci-lint, govulncheck.

### Sécurité

- Go 1.26.11 et `golang.org/x/net` v0.60.0 : corrige GO-2026-6859, GO-2026-6809 et GO-2026-6617.

### Corrigé

- Problèmes : un pod en boucle de crash est signalé critique (`CrashLoopBackOff`) aussi quand le kubelet laisse le conteneur terminé pendant le back-off (Kubernetes récents).
- Logs `--previous` : lisent l'instance qui vient de crasher pendant le back-off, et réessaient quand le kubelet n'a pas encore le fichier.
- Métriques : la première liste après la découverte de l'API metrics démarre bien la collecte.
- Windows : le journal d'audit peut être tourné par un autre processus Vigie ; les entrypoints de plugins `bin/x` trouvent `bin/x.exe`.

[Unreleased]: https://github.com/theo-mrn/vigie/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/theo-mrn/vigie/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/theo-mrn/vigie/releases/tag/v0.1.0
