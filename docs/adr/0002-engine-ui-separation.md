# ADR 0002 — Séparation moteur / UI

- Statut : accepté (2026-06-05)

## Contexte
ARCHITECTURE.md §4.2 impose qu'une future GUI ou UI web puisse réutiliser le moteur.

## Décision
- `internal/core/...` n'importe jamais `charm.land/*`, `github.com/charmbracelet/*` ni `internal/tui`.
- `internal/tui` n'importe ni `k8s.io/client-go`, ni `k8s.io/api`, ni `internal/core/{cache,cluster}`.
- La TUI parle au moteur **uniquement** par l'interface `engine.Engine` (`internal/core/engine`), qui ne renvoie que des données prêtes à afficher (`render.Row`, `render.Details`, `action.Plan`…).
- Ces règles sont vérifiées par `depguard` (`.golangci.yml`) en CI.

## Conséquences
- La TUI se teste avec un faux moteur (`internal/core/engine/enginetest`), sans cluster.
- Les actions qui doivent rendre la main au terminal (`exec`, `edit`) renvoient un `action.TerminalCommand`, dont les méthodes correspondent à ce qu'attend `tea.ExecProcess`, sans que le moteur importe Bubble Tea.
