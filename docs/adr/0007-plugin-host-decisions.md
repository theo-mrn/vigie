# ADR 0007 — Décisions côté hôte des plugins

- Statut : accepté (2026-08-18)
- Complète : ADR 0006. Amende : ARCHITECTURE.md §9.4 et §9.7.

## Décisions

1. **Format des kinds.** Les plugins désignent un type de ressource par son ID moteur `resource[.group]` (`pods`, `applications.argoproj.io`), dans les manifestes (`kinds`, `k8s:read:<kind>`) comme sur le fil. La forme `argoproj.io/applications` de l'exemple §9.4 est remplacée.
2. **SDK.** `Run` renvoie `(Result, error)`, pour transmettre un message et une sortie. Le faux hôte s'appelle `pkg/sdk/sdktest`, et non `sdk/testing`, pour ne pas masquer le package standard `testing`.
3. **Délais et confirmation.** Pendant qu'une confirmation est affichée à l'utilisateur, l'hôte **suspend** le délai de travail de la requête en cours. Le délai utilisateur (5 min) s'applique à la place.
4. **Contextes.** Un plugin ne peut viser que les contextes ouverts dans Vigie. Pour les autres, l'hôte répond `InvalidTarget`.
5. **Collisions d'IDs.** Les IDs des contributions natives sont réservés. Si deux plugins déclarent le même ID, le premier activé (ordre alphabétique des noms) le garde et la contribution de l'autre est refusée, avec un avertissement visible dans la vue Plugins. Les IDs ne sont pas préfixés automatiquement, pour que les surcharges de touches dans `config.yaml` restent lisibles.
6. **Nouveaux hooks.** Les ajouts de l'ADR 0006 sont acceptés : `security/findings`, `status/render`, `k8s/unwatch` et `storage/delete`.
7. **Module du SDK** *(remplacé par l'ADR 0013)*. Il reste dans le module racine pour l'instant. Un `go.mod` séparé dans `pkg/sdk` imposerait une directive `replace`, qui casse `go install …/cmd/vigie@latest`. Grâce au module graph pruning, un auteur de plugin ne compile de toute façon que les dépendances du SDK (bibliothèque standard + yaml.v3). On le séparera à la première version publiée du SDK, avec des tags `pkg/sdk/vX.Y.Z`.
8. **Builds de développement.** Une version `dev` ou une pré-version de Vigie satisfait toute contrainte `vigie:`, avec un avertissement dans les logs. Une version publiée est comparée strictement en semver.
9. **Façade.** La TUI consomme les contributions par `engine.Contributions` (commandes, onglets, vues, segments de statut, `UIEvents`/`RespondConfirm`, gestion des plugins). Elle ne sait pas si une contribution vient d'un plugin, sauf pour afficher le badge de `Source`.
