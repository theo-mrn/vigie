# ADR 0013 — Plugins v2 : WASM, hooks et outillage d'équipe

- Statut : accepté
- Date : 2026-12-20
- Complète : ADR 0006. Amende : ADR 0007 (décision 7).

## Contexte

Un plugin T2 est un processus lancé avec les droits de l'utilisateur : ses permissions `network:` et `fs:` ne sont qu'une déclaration. La v0.5.0 ajoute l'isolation réelle, trois extensions du protocole nécessaires aux plugins officiels (Helm, coûts, cert-manager) et de quoi partager un jeu de plugins dans une équipe.

## Décisions

### Runtime

1. **WASM au-dessus de `wazero`, avec le même protocole et le même SDK.** Le module parle JSON-RPC sur ses entrées-sorties standard, comme un processus. Un plugin change de runtime en changeant de cible de compilation.
2. **Le réseau passe par l'hôte** (`net/fetch`). Un module n'a pas de socket. Vigie fait la requête si l'URL est couverte par une permission `network:<url>`, et revérifie à chaque redirection. Le SDK fournit un `http.Client` ordinaire (`sdkhttp`).
3. **`fs:` monte des répertoires précis**, en lecture seule sauf `fs:write`. `kubeconfig` est refusé dès le manifeste pour un plugin WASM : il annulerait l'isolation.

### Protocole (v1, rétro-compatible)

4. **`k8s:secrets:type=<type>`** ne démasque que les Secrets de ce type. Le type est lu par Vigie sur l'objet reçu du cluster, jamais sur ce que dit le plugin.
5. **`problems/detect` est mis en cache** (30 s par contexte et namespace), et le tiroir affiche le résultat précédent en attendant : un plugin lent ne ralentit pas la liste. Il y a une seule entrée par objet, la plus grave ; à gravité égale, celle de Vigie.
6. **Les lignes d'une vue ont un pseudo-type** (`<vue>.view.vigie`), pour réutiliser tels quels le circuit des actions et celui des onglets. Une ligne qui a disparu ou qui désigne un autre objet est refusée. L'aperçu d'une écriture liste les objets réels derrière les lignes.

### Équipe

7. **`plugins.lock` porte l'empreinte de la release** (`releaseSha256`) et la plateforme du binaire (`platform`). Le binaire diffère d'un système à l'autre, pas la release : un lock écrit sur macOS se vérifie ainsi sous Linux.
8. **Les permissions d'un lock partagé ne valent pas accord.** `vigie plugin sync` demande à chacun d'accepter chaque nouveau plugin. `--yes` n'accepte que des plugins signés, avec les permissions du lock ou de `--allow`.
9. **`search` vérifie vraiment la signature** de la dernière release, sans télécharger le plugin. N'importe qui peut utiliser le topic GitHub : apparaître dans les résultats n'est pas une recommandation, et la commande le dit.
10. **Plusieurs plugins par dépôt.** La source est `github.com/owner/repo/plugin@vX.Y.Z` et la release porte le tag `plugin/vX.Y.Z`. La signature doit venir de ce tag précis : la release d'un plugin ne peut pas en valider un autre du même dépôt. « Dernière version » veut dire la plus haute version stable parmi les 100 dernières releases.

### SDK

11. **`pkg/sdk` est un module Go séparé**, avec ses tags `pkg/sdk/vX.Y.Z`. Le module racine l'exige sans `replace`, qui casserait `go install …/cmd/vigie@latest`. Le dépôt contient un `go.work` qui ne sert qu'au développement. `make check-sdk-tag`, lancé par le workflow de release, refuse de publier Vigie si le SDK a changé sans nouveau tag.

## Conséquences

- **Ordre de publication** : le tag `pkg/sdk/v0.5.0` doit être poussé avec le commit qui sépare le module, ou avant. Sans lui, `go install` et `go mod tidy` échouent.
- Après un changement du SDK : nouveau tag, puis mise à jour du `require` racine, du `replace` de `go.work` et de `scaffold.SDKVersion` (un test vérifie ce dernier).
- `./...` depuis la racine ne couvre pas `pkg/sdk` : la CI et le Makefile lancent `./... ./pkg/sdk/...`.
- Un module WASM est plus gros (environ 5 Mo) et plus lent au calcul qu'un binaire natif. Sa compilation est gardée en cache.
