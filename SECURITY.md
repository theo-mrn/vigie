# Politique de sécurité

Vigie est un outil de sécurité : on traite les vulnérabilités qui le concernent en priorité, et sa chaîne de distribution est elle-même vérifiable (voir [`docs/security-model.md`](docs/security-model.md)).

## Versions maintenues

| Version | Correctifs de sécurité |
|---|---|
| Dernière version mineure publiée | ✅ |
| Versions antérieures | ❌ — mettez à jour |

Tant que le projet est en `0.x`, seule la dernière release reçoit des correctifs.

## Signaler une vulnérabilité

**N'ouvrez pas d'issue publique.**

Utilisez le signalement privé de GitHub : onglet **Security → Report a vulnerability** du dépôt [`theo-mrn/vigie`](https://github.com/theo-mrn/vigie/security/advisories/new).

Indiquez si possible :

- la version (`vigie version --json`) et la plateforme ;
- l'impact (fuite de secret, contournement d'un garde-fou, exécution de commande…) ;
- un scénario de reproduction minimal (manifestes, config Vigie, étapes) ;
- si vous avez déjà une idée de correctif.

Ne joignez **jamais** de vrai kubeconfig, token ou valeur de Secret : remplacez-les par des valeurs factices.

## Ce qui se passe ensuite

| Étape | Délai visé |
|---|---|
| Accusé de réception | 3 jours ouvrés |
| Première évaluation (sévérité, périmètre) | 7 jours |
| Correctif publié pour une vulnérabilité critique ou haute | 30 jours |

Le correctif est publié dans une release signée, avec un GitHub Security Advisory (et un CVE si pertinent). Vous êtes crédité dans l'advisory, sauf si vous préférez rester anonyme.

## Périmètre

Dans le périmètre, par exemple :

- une valeur de Secret qui apparaît en clair (écran, cache, logs internes, audit, presse-papiers non vidé) sans action explicite ;
- une écriture possible sans confirmation, en mode lecture seule ou sur un contexte protégé sans retaper le nom ;
- une écriture absente du journal d'audit ;
- une injection via un nom de ressource, un label ou une annotation (terminal, arguments des plugins T1) ;
- un problème de la chaîne de release (signature, SBOM, provenance, image).

Hors périmètre :

- les actions qu'un plugin T1/T2 peut faire avec les droits de l'utilisateur : c'est une limite documentée, pas une faille (voir [§ plugins du modèle de sécurité](docs/security-model.md#plugins--ce-que-vigie-garantit-et-ce-quil-ne-garantit-pas)) ;
- les vulnérabilités de Kubernetes, de `kubectl` ou de vos plugins d'authentification ;
- ce que vos droits RBAC vous permettent déjà de faire.
