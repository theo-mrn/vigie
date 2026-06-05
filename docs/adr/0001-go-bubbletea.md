# ADR 0001 — Go + Bubble Tea v2

- Statut : accepté (2026-06-05)

## Contexte
Vigie est un client Kubernetes en terminal. ARCHITECTURE.md §3.2 compare Go et Rust (Ratatui + kube-rs).

## Décision
- **Go 1.26**, avec `k8s.io/client-go` v0.37.3 (dernière stable ; la 0.38 est encore en RC).
- **Bubble Tea v2** (`charm.land/bubbletea/v2` v2.2.0) : la v2 est stable, on l'utilise donc comme ARCHITECTURE.md §0.5 le demande. Bubbles v2 (`charm.land/bubbles/v2`) et Lip Gloss v2 (`charm.land/lipgloss/v2`) suivent.
- Les chemins d'import Charm v2 sont `charm.land/...` (et non plus `github.com/charmbracelet/...`).

## Conséquences
- On a accès à l'écosystème Go (client-go, Trivy, Kyverno, printers kubectl) sous forme de bibliothèques.
- En Bubble Tea v2, `View()` renvoie un `tea.View` (et plus une `string`), les messages clavier sont `tea.KeyPressMsg` et la souris s'active dans la vue. Le code TUI suit cette API.
