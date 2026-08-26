# ADR 0008 — Tiroir et vue « Problèmes »

- Statut : accepté
- Date : 2026-08-26

## Contexte

À l'usage, on ouvre Vigie surtout pour répondre à une question : « qu'est-ce qui ne va pas ? ». Y répondre demandait de parcourir les pods, puis les deployments, les jobs, les nœuds, les events… dans chaque namespace. ARCHITECTURE.md ne prévoyait que des listes par type et la vue « Security overview » (posture, pas santé).

## Décision

1. **Détection pure, dans le cœur** : `internal/core/problems` est une fonction pure `Detect(Input, Options) []Problem` sur des objets typés et une horloge, sans I/O. Elle est testée par tables (plus de 150 cas) et réutilisable par un futur frontend.
2. **Moteur** : `Engine.Problems(namespace) ProblemReport` lit le cache (pods, ReplicaSets, workloads, jobs, nœuds en portée cluster, PVC, events, et les CRD connues si le cluster les sert). Le rapport est mémorisé 900 ms par namespace : l'UI le demande plusieurs fois par image. `Unreadable` nomme les types refusés par RBAC : un problème inconnu n'est pas une absence de problème.
3. **Signal plutôt qu'exhaustivité** :
   - délai de grâce de 3 minutes pour les états transitoires, et d'une minute pour un pod non planifiable ;
   - les objets retenus pendant ce délai le sont aussi pour leurs events, sinon le délai ne s'appliquerait jamais ;
   - un objet, une ligne, avec son problème le plus grave ;
   - un workload n'est listé que si aucun de ses pods actifs ne l'est. Un pod évincé ou en cours de suppression n'explique pas l'état de son workload ;
   - pour un CronJob, seul le dernier job compte.
4. **CRD courantes** : Argo CD (`health`, `sync`, `operationState`), et `Ready` / `Stalled` pour cert-manager, Flux, CloudNativePG et External Secrets. La liste est fermée (`problems.CustomKinds`) : surveiller toutes les CRD coûterait un informer par type.
5. **UI** :
   - un **tiroir** en bas de chaque écran liste les problèmes du namespace sous la vue ouverte. Il prend au plus un quart du corps et se masque quand rien n'échoue ;
   - `P` lui donne le focus : `Entrée` ouvre l'objet dans sa liste, `l` ses logs, `Échap` rend le focus. `P` à nouveau le masque ;
   - le compteur est affiché dans l'en-tête de tous les écrans, même tiroir masqué ;
   - l'écran de démarrage reste la liste habituelle : un premier essai en écran d'accueil a été écarté, l'utilisateur voulant garder sa vue de travail et voir les problèmes à côté ;
   - `:problems` ouvre la liste complète en plein écran. C'est une `ListView` sur une source *mixte*, où chaque ligne porte son propre type, avec panneau de détail, filtre et actions du type de la ligne. C'est une vue racine, comme `:pods`.
6. **CLI** : `vigie problems` produit le même rapport (`--json`, `--fail-on critical|warning`) pour les scripts et la CI.

## Conséquences

- Afficher la vue ou l'en-tête maintient chauds une dizaine d'informers dans la portée courante (cluster entier avec `-A`). C'est le même ordre de coût que la vue sécurité.
- `Target.Columns` décrit désormais `Row.Cells` index par index (`table.SourceColumns`). L'ancien `table.Columns()` incluait la pseudo-colonne NAMESPACE et omettait les colonnes wide masquées, ce qui décalait le résumé de détail et l'onglet Sécurité en mode `-A`.
