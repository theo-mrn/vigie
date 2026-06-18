# ADR 0003 — Cellules sémantiques, colonnes d'âge et façade `engine`

- Statut : accepté (2026-06-18)
- Amende : ARCHITECTURE.md §5.4 (`Row.Cells []string`)

## Contexte
§5.4 définit `Row.Cells []string`. Or §9.11 exige des colonnes **asynchrones** (cellule « en attente ») et un rendu par **attributs sémantiques**. §6.2 exige un tick d'1 s pour les âges, mais re-rendre 10 000 objets chaque seconde contredit l'objectif « CPU ~0 % au repos ».

## Décision
1. `Row.Cells` devient `[]render.Cell{Text, Health, Attr, Pending}`. Un plugin renvoie exactement ces champs (`health`, `emphasis|muted|code`).
2. `Column` gagne un `ID` stable, une `Source` et un `Type`. `ColumnAge` signale une cellule recalculée par la table à partir de `Row.Created`, **pour les seules lignes visibles**. Le tick d'1 s ne reformate donc qu'environ une page de lignes.
3. `Row.Age` est remplacé par `Row.Created` (l'âge est dérivé), et `Row` porte `ResourceVersion` (cache des colonnes plugin, §9.6) et `Labels` (filtre `l:app=api`).
4. Une façade `internal/core/engine.Engine` regroupe ce que la TUI consomme. Chaque `Snapshot`/`Change` porte un `SessionID` pour ignorer les messages d'une session qui n'est plus active (§6.2).
5. Le circuit d'écriture unique est `action.Executor` : `Plan` (preview + garde-fous, n'écrit jamais), puis confirmation par l'UI, puis `Execute` (exécution + audit).
