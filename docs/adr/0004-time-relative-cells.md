# ADR 0004 — Cellules relatives au temps

- Statut : accepté (2026-06-18)
- Complète : ADR 0003

## Contexte
Seules les colonnes `ColumnAge` étaient recalculées à l'affichage. Les autres valeurs temporelles devenaient périmées entre deux modifications de l'objet : LAST SEEN des events, LAST SCHEDULE des CronJobs, durée d'un Job en cours, « (3m ago) » de RESTARTS, colonnes `date` des CRD.

## Décision
`render.Cell` gagne deux champs : `Time time.Time` et `Template string` (par exemple `"14 ({age} ago)"`, ou `""` pour `"{age}"`). La table remplace `{age}` par `FormatAge(Time, now)` au moment de l'affichage, et seulement pour les lignes visibles. `Text` garde la valeur rendue au moment du rendu, pour le filtrage et en repli. Le tri d'une colonne temporelle utilise `Time`.

## Conséquences
Le tick d'1 s garde des valeurs justes sans re-rendre les objets. Les plugins peuvent renvoyer `time` et `template` sur le fil.
