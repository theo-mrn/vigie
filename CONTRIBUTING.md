# Contribuer à Vigie

Merci de votre intérêt ! Ce document explique comment le projet est organisé et ce qu'on attend d'une contribution. La conception complète est dans [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) : c'est la source de vérité, lisez au moins les sections 1 à 4 avant une contribution importante.

Une vulnérabilité ? **Pas d'issue publique** : voir [SECURITY.md](SECURITY.md).

## Prérequis

- Go 1.26 (la version exacte est dans `go.mod`) ;
- `golangci-lint` v2.15 (`make lint` le cherche dans le `PATH` puis dans `~/go/bin`) ;
- pour les tests d'intégration et de bout en bout : Docker, [`kind`](https://kind.sigs.k8s.io) et `kubectl`.

## Cibles make

| Cible | Rôle |
|---|---|
| `make build` | binaire `bin/vigie` (statique, `-trimpath`, version injectée) |
| `make run ARGS="-n payments"` | construit puis lance sur le contexte courant |
| `make test` / `make test-race` | tests unitaires (avec le détecteur de courses) |
| `make cover` | couverture |
| `make bench` | benchmarks (rendu, filtre, table) |
| `make lint` | golangci-lint, dont la règle depguard des couches |
| `make fmt` | gofmt + goimports |
| `make vuln` | govulncheck |
| `make kind-up` / `make kind-down` | crée / supprime le cluster kind `vigie-dev` avec les workloads de `testdata/e2e/seed.yaml` |
| `make kind-seed` / `make kind-wait` | ré-applique les workloads / attend qu'ils soient prêts |
| `make integration` | tests d'intégration du moteur sur kind (`-tags integration`) |
| `make e2e` | tests de bout en bout sur kind (`-tags e2e`) |
| `make smoke` | ouvre tous les écrans du vrai binaire, plugins installés compris, en grand et en petit terminal : signale plantages, erreurs, chargements sans fin et colonnes de plugin absentes, et mesure mémoire et CPU au repos. En lecture seule : `make smoke SMOKE_CONTEXT=<contexte>` marche sur n'importe quel cluster. Demande `tmux`. À lancer avant chaque `make install` |
| `make release-check` | valide `.goreleaser.yml` |
| `make release-snapshot` | build de release complet en local, sans rien signer ni publier |
| `make actionlint` | lint des workflows GitHub |

Une démo sans cluster : `go run ./cmd/vigie --demo` (flag caché, faux cluster en mémoire).

## La règle des couches

Elle ne se négocie pas (ARCHITECTURE.md §4.2) et `golangci-lint` la vérifie (`depguard`, `.golangci.yml`) :

- `internal/core/**` (le moteur) n'importe **jamais** Bubble Tea, Lip Gloss, Bubbles, ni `internal/tui`. Il doit rester réutilisable par une autre interface.
- `internal/tui/**` ne parle **jamais** à l'API server et ne manipule **jamais** d'objet Kubernetes brut (`*corev1.Pod`…) : il passe par `engine.Engine` et consomme des types du moteur (`render.Row`, `render.Details`, `security.Finding`…).
- `pkg/sdk/**` est public et n'importe rien de `internal/`.

Et dès maintenant, même avant les plugins RPC (§9.11) :

- toute action, colonne, onglet, règle, commande ou vue passe par un **registre**, avec un `ID` stable et une `Source` ; pas de liste codée en dur dans la TUI ;
- toute écriture passe par l'exécuteur unique (aperçu, confirmation, audit) ;
- le rendu passe par des attributs sémantiques (santé, emphase), pas des styles en dur.

## Conventions de code

- `gofmt`/`goimports` (préfixe local `github.com/theo-mrn/vigie`), golangci-lint sans avertissement.
- Erreurs enveloppées (`fmt.Errorf("…: %w", err)`), pas de `panic` hors de `main`. Côté UI, une erreur devient un toast ou une ligne d'erreur, jamais un crash.
- Pas d'état global : dépendances injectées.
- Toute opération réseau prend un `context.Context` annulable. Aucun appel bloquant dans `Update` ou `View` : les I/O passent par des `tea.Cmd`.
- **Jamais rien sur stdout/stderr** pendant que la TUI tourne : `log/slog` vers le fichier de log.
- **Jamais de valeur de Secret** dans un log, un message, une erreur ou l'audit.
- Les nouvelles dépendances s'ajoutent avec `go get`, épinglées sur une version stable, et se justifient dans la PR.

## Tests

- `render/` et `security/posture` : tests table-driven avec des fixtures YAML dans `testdata/`.
- `cache/`, `action/` : fake clientset (`client-go/kubernetes/fake`).
- TUI : `teatest` v2 et golden files (`internal/tui/testdata/*.golden`) sur le faux moteur `enginetest`. Pour régénérer après un changement visuel voulu : `go test ./internal/tui/ -update`, puis relisez le diff des goldens.
- Le SDK (`pkg/sdk`) est un module Go à part : `./...` ne le couvre pas, utilisez `make test` ou `go test ./... ./pkg/sdk/...`. Après un changement du SDK, il faut un nouveau tag `pkg/sdk/vX.Y.Z` avant la prochaine release ([ADR 0013](docs/adr/0013-plugins-v2.md)).
- Un fichier de test ne doit pas se terminer par `_wasm_test.go`, `_windows_test.go`, etc. : Go l'ignore en silence sur les autres plateformes.
- Intégration (`-tags integration`) : le moteur réel contre le cluster kind seedé.
- Bout en bout (`test/e2e`, `-tags e2e`) : le moteur réel **et** le modèle TUI réel pilotés au clavier par teatest, contre kind. Scénarios : démarrage → navigation → logs en direct → suppression confirmée (vérifiée par l'API et dans l'audit), annulation, lecture seule (globale et par contexte), contexte protégé. Ils lisent le contexte dans `VIGIE_E2E_CONTEXT` (ou `VIG_E2E_CONTEXT`) et sont ignorés sans. `VIGIE_E2E_SNAPSHOTS=<dossier>` enregistre des captures texte de l'écran.

```sh
make kind-up        # une fois
make e2e
```

Les tests e2e créent et suppriment des pods jetables `e2e-victim-*` dans `payments` ; ils ne touchent pas aux workloads seedés.

## Décisions d'architecture (ADR)

Une décision qui engage le projet (dépendance, format, protocole, écart avec ARCHITECTURE.md) s'écrit dans un ADR court : `docs/adr/NNNN-titre-court.md`, numéro suivant, en français, avec **Contexte**, **Décision**, **Conséquences** (et les alternatives écartées si utile). Si une règle d'ARCHITECTURE.md vous paraît mauvaise une fois dans le code, proposez un amendement plutôt que de dévier sans le dire.

## Commits et pull requests

Les messages suivent les [Conventional Commits](https://www.conventionalcommits.org/fr/) : les notes de release sont générées à partir d'eux.

```
feat(logs): filtre regex dans la vue des logs
fix(cache): ne pas perdre la sélection après un resync
sec(audit): caviarder les paramètres « token »
perf(table): ne formater que les lignes visibles
docs: guide de configuration
refactor(render)!: Cell.Time remplace Cell.Age      # « ! » = changement cassant
```

Types : `feat`, `fix`, `sec`, `perf`, `refactor`, `docs`, `test`, `ci`, `chore`, `style`. Les `docs`, `test`, `ci`, `chore` et `style` n'apparaissent pas dans les notes de release.

Avant d'ouvrir une PR :

- [ ] `make lint test` passent (et `make e2e` si vous touchez au moteur, aux actions ou à la TUI) ;
- [ ] les nouveaux comportements sont testés ; les goldens modifiés sont relus ;
- [ ] la documentation utilisateur (`docs/`, `README.md`) est à jour si le comportement visible change ;
- [ ] une ligne dans `CHANGELOG.md` (section `Unreleased`) pour un changement notable ;
- [ ] pas de secret, de kubeconfig ou de nom de cluster réel dans le code, les fixtures ou les captures.

## Releases

Elles sont entièrement automatisées (`.github/workflows/release.yml`, [ADR 0005](docs/adr/0005-release-supply-chain.md)) : pousser un tag `vX.Y.Z` suffit. Le workflow construit, signe, publie et vérifie. Avant de taguer, déplacez les entrées `Unreleased` de `CHANGELOG.md` sous la nouvelle version.
