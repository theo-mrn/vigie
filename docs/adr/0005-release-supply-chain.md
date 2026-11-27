# ADR 0005 — Chaîne de release et supply chain

- Statut : accepté (2026-11-27)
- Met en œuvre : ARCHITECTURE.md §3.3, §12, phase 5 « Release signée »

## Contexte
Vigie lit des clusters de production avec les droits de son utilisateur. Un binaire compromis aurait accès à tout ce que ce kubeconfig permet. Pour un outil qui se présente comme « sécurité d'abord », l'utilisateur doit pouvoir vérifier ce qu'il installe : qui l'a construit, à partir de quel code, avec quelles dépendances. Et cette vérification doit tenir en quelques commandes.

## Décision

**Construction** — GoReleaser v2 (`.goreleaser.yml`), sur des tags `v*` uniquement, dans GitHub Actions (`.github/workflows/release.yml`) :
- binaires statiques `CGO_ENABLED=0`, `-trimpath`, horodatages issus du commit (`mod_timestamp`, `mtime`) : même commit et même toolchain donnent les mêmes octets ;
- linux/darwin/windows × amd64/arm64, archives `tar.gz` (`zip` sous Windows), paquets `.deb`/`.rpm` (nfpm), tarball des sources ;
- `go mod verify` avant la construction ; pas de cache Go restauré dans le job de release (pas d'empoisonnement de cache vers un artefact signé) ;
- version, commit et date injectés par `-ldflags -X` dans `internal/version` ; `vigie version` affiche en plus la version de client-go lue dans les build infos.

**SBOM** — CycloneDX JSON par syft pour chaque archive et pour les sources (`*.cdx.json`), plus l'attestation SBOM de BuildKit pour l'image. Les SBOM sont listés dans `checksums.txt`.

**Signature** — cosign **keyless** (Sigstore) : pas de clé privée à garder ni à faire tourner. Le job reçoit un token OIDC GitHub (`id-token: write`), Fulcio émet un certificat éphémère dont l'identité est le workflow de release au tag publié, et la signature est inscrite dans le journal de transparence Rekor.
- `checksums.txt` est signé (bundle Sigstore `checksums.txt.sigstore.json`). Comme il contient le sha256 de chaque archive, paquet, SBOM et tarball de sources, une seule signature couvre tout.
- L'image est signée **par digest**, jamais par tag.

**Provenance** — SLSA niveau 3 par `slsa-framework/slsa-github-generator` : générateur générique pour les assets (`vigie.intoto.jsonl` attaché à la release), générateur conteneur pour l'image (attestation poussée dans ghcr.io). Ces workflows réutilisables sont référencés **par tag** (`@v2.1.0`) et non par SHA : `slsa-verifier` authentifie le builder par son tag. C'est la seule exception à l'épinglage par SHA.

**Image OCI** — `gcr.io/distroless/static-debian13:nonroot` épinglée par digest, multi-arch (amd64, arm64), construite à partir des binaires déjà compilés (`dockers_v2`) : pas de compilateur, de shell ni de gestionnaire de paquets, uid 65532.

**Homebrew** — un *cask* (`homebrew_casks`, les `brews` étant dépréciés par GoReleaser) dans `theo-mrn/homebrew-tap`. Les binaires macOS ne sont pas notarisés par Apple (compte développeur payant, secrets de signature à gérer en CI) : le cask retire l'attribut de quarantaine après installation. L'intégrité vient du sha256 du cask, tiré de `checksums.txt` signé. La notarisation pourra être ajoutée plus tard (GoReleaser la gère) sans changer le reste.

**Hygiène CI** — toutes les actions épinglées par SHA de commit (tag en commentaire), Dependabot pour les actions, les modules Go et le digest de l'image de base ; `permissions` minimales par job (`permissions: {}` au niveau du workflow de release) ; `persist-credentials: false` ; la CI construit un snapshot GoReleaser à chaque PR (rien n'est signé ni publié hors des tags).

**Vérification en bout de chaîne** — un dernier job du workflow de release télécharge la release publiée et la vérifie avec les commandes documentées pour les utilisateurs (`cosign verify-blob`, `sha256sum -c`, `slsa-verifier verify-artifact`, `cosign verify`, `slsa-verifier verify-image`). Une release invérifiable échoue visiblement.

**Notes de version** — générées depuis les Conventional Commits (groupes : breaking, security, features, fixes, performance) ; `CHANGELOG.md` garde un résumé lisible à la main.

## Alternatives écartées
- **Clé cosign longue durée** : une clé de plus à protéger et à faire tourner, et sa compromission passerait inaperçue. Le keyless lie la signature à une identité vérifiable (dépôt + workflow + tag) et publie chaque signature dans Rekor.
- **`ko` pour l'image** : très bien pour du Go pur, mais un seul outil (GoReleaser) pour tous les artefacts donne une seule liste de checksums et une seule configuration à auditer.
- **Formule Homebrew compilée depuis les sources** : nécessiterait Go chez l'utilisateur et ne servirait pas le binaire signé.
- **`gomod.proxy: true`** (reconstruire depuis proxy.golang.org) : utile une fois le dépôt public et les tags sur le proxy ; à réévaluer après la première release.

## Conséquences
- À mettre en place une fois par le mainteneur : le dépôt `theo-mrn/homebrew-tap`, le secret `HOMEBREW_TAP_TOKEN` (token à grain fin, `contents: write` sur ce seul dépôt), les packages ghcr.io publics, et une adresse de mainteneur réelle dans `nfpms.maintainer`.
- Toute modification de `release.yml` change l'identité attendue des signatures (le chemin du workflow fait partie du certificat) : la documentation de vérification doit suivre.
- `make release-check` et `make release-snapshot` valident la configuration en local, sans rien signer ni publier.
