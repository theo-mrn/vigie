# ADR 0010 — Monitoring du cluster (CPU, mémoire, disque)

- Statut : accepté
- Date : 2026-12-04

## Contexte

Vigie montrait l'usage CPU/mémoire d'un pod ou d'un nœud (metrics-server), avec un historique de 15 minutes. Mais seulement pendant qu'une liste de pods ou de nœuds était à l'écran : aucune vue d'ensemble du cluster, pas d'évolution dans le temps, et rien sur le disque. L'utilisateur veut un monitoring simple : l'évolution de la RAM et du CPU du cluster, et le remplissage des disques.

ARCHITECTURE.md §1.3 exclut une base de séries temporelles. Ce choix tient : tout reste en mémoire.

## Décision

1. **Historique en mémoire, depuis le lancement** : avec `MetricsOptions.Background` (activé par l'application, désactivé dans les tests), le moteur relève les métriques des nœuds pendant toute la vie de la session, sans attendre qu'un écran les affiche. Cela coûte une requête metrics-server toutes les 15 s. Il garde 480 échantillons, soit 2 h, pour le cluster et pour chaque nœud. Rien n'est écrit sur disque : l'historique repart de zéro à chaque lancement.
2. **Disque par l'API stats du kubelet** : `GET /api/v1/nodes/<nœud>/proxy/stats/summary`, une requête par nœud toutes les 60 s, 4 en parallèle au plus. On en tire :
   - le système de fichiers racine du nœud (`node.fs`) et celui des images s'il est séparé (`runtime.imageFs`) ;
   - le remplissage des PVC montés par les pods (`pods[].volume[].pvcRef`), dédoublonnés par PVC.
   Cette API demande le droit `nodes/proxy`. Sans ce droit, la source est « refusée » et l'interface le dit. On réessaie après 5 minutes, comme pour metrics-server.
3. **Moteur** : `Engine.ClusterUsage() ClusterUsage` lit le cache :
   - l'historique du cluster (une somme par tour de relevé, avec l'allocatable de ce tour, car le nombre de nœuds peut changer) ;
   - chaque nœud : usage, historique, allocatable, disque et historique du disque ;
   - les volumes, du plus plein au moins plein ;
   - l'état de chaque source (`SourcePending`, `SourceOK`, `SourceForbidden`, `SourceUnavailable`).
4. **Problèmes** : `problems.Input` reçoit l'usage des nœuds et des volumes. La détection reste pure. Les seuils sont dans `internal/core/problems` :
   - mémoire d'un nœud : avertissement dès 90 % de l'allocatable, critique dès 97 % ;
   - CPU d'un nœud : avertissement dès 90 % en moyenne sur 5 minutes, jamais critique (un CPU saturé ralentit, il ne casse rien) ;
   - disque d'un nœud : avertissement dès 85 % (seuil d'éviction du kubelet), critique dès 95 % ;
   - PVC : avertissement dès 90 %, critique dès 97 %.
   Le problème est porté par le nœud ou le PVC : une ligne par objet, la plus grave l'emporte.
5. **UI : vue « Cluster »** (`:cluster`, première entrée de la section Overview de la barre latérale) :
   - deux graphiques en aire, CPU et mémoire, en % de l'allocatable, avec une échelle fixe de 0 à 100 % pour comparer honnêtement. Chaque graphique a sa valeur actuelle en titre (« 34 % · 2.1 / 6 cores ») et son min, sa moyenne et son max sur la fenêtre ;
   - une ligne pour le disque cumulé des nœuds ;
   - une fenêtre de temps de 15 min, 1 h ou 2 h (touche `w`). Les échantillons sont regroupés par colonne (moyenne) pour que le graphique remplisse la largeur ;
   - un tableau des nœuds : statut, CPU, mémoire et disque, chacun en barre avec son pourcentage coloré selon les seuils, plus une mini-courbe CPU et mémoire ;
   - un tableau des PVC les plus pleins ;
   - `Tab` passe d'un tableau à l'autre. `Entrée` ouvre le nœud ou le PVC dans sa liste ;
   - en dessous de 120 colonnes, les deux graphiques s'empilent ;
   - quand une source manque, sa place affiche la raison (« metrics-server absent », « droit nodes/proxy refusé ») au lieu d'un graphique vide.

## Conséquences

- Une requête metrics-server toutes les 15 s et une requête kubelet par nœud et par minute, pendant toute la session. Sur un gros cluster, le disque coûte plus : la concurrence est bornée, et l'intervalle se règle (`ClusterOptions.DiskInterval`).
- La mémoire reste bornée : 480 échantillons par nœud plus 120 échantillons de disque. Pour 100 nœuds, cela fait moins de 2 Mo.
- Les historiques de nœud de `Engine.Metrics` passent à 2 h (le panneau Usage n'en affiche que ce que sa largeur permet).
- ARCHITECTURE.md §1.3 est précisé : toujours pas de TSDB, mais un historique en mémoire depuis le lancement.
