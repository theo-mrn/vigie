# ADR 0016 — Écrans par application : cartes, frise, flux

- Statut : accepté
- Date : 2026-12-22

## Contexte

Les listes montrent un type d'objet à la fois. Pour savoir si une application va bien, depuis quand elle va mal et ce dont elle dépend, il fallait passer des Pods au Deployment, au Service, aux events et aux logs. Trois représentations y répondent : une carte par application, une frise dans le temps et un schéma de flux.

## Décision

1. **Trois vues en plus, rien de remplacé** : `:apps`, `:timeline` et `:flow`. La touche `a` ouvre les cartes, puis passe d'un écran au suivant en gardant l'application sélectionnée. L'écran de départ reste la liste. Changer de namespace ou de contexte garde l'écran ouvert.
2. **Une application est un workload** : Deployment, StatefulSet, DaemonSet, ou tout autre contrôleur de pods de premier niveau (ressource d'un opérateur). Les pods de Jobs, les pods statiques et les pods isolés sont seulement comptés.
3. **`internal/core/apps`** est une fonction pure des objets en cache, comme `problems`. `Engine.Apps(namespace)` la mémorise et ne la relance que si le cache a changé, au rythme de la détection des problèmes.
4. **Liens** : les références (Service, Ingress, HTTPRoute, ConfigMap, Secret, PVC) sont sûres. Les appels entre applications ne sont pas connus de Kubernetes : ils sont **devinés** à partir des noms d'hôte dans les variables d'environnement littérales, puis dessinés en pointillés et annoncés comme tels. Aucune valeur de variable n'est affichée ni gardée, et aucun Secret n'est lu.
5. **Lien cassé** : un appel deviné passe au rouge quand la raison de la panne nomme ce Service avec un échec de connexion (« refused », « timeout »…). Sinon, rien n'est affirmé.
6. **Dernière ligne avant le crash** : lue dans les logs du conteneur précédent, une fois par crash et pour 4 pods au plus par rafraîchissement.
7. **Historique en mémoire** : à chaque détection, le moteur note les périodes en problème de chaque workload (24 h et 500 périodes au plus). Le début connu d'un problème est repris même s'il précède le lancement. Le reste du temps non observé est dessiné comme **inconnu**, jamais comme sain. Les rollouts viennent des ReplicaSets, les redémarrages du dernier arrêt des conteneurs, les avertissements des events.
8. **Tiroir des problèmes** masqué sur ces écrans, qui montrent déjà les pannes. `P` l'affiche tant qu'il a le focus.

## Conséquences

- Pas de cause affichée du type « Secret modifié par X » : `managedFields` est retiré du cache.
- Un seul redémarrage par conteneur est daté, le dernier : Kubernetes n'en garde pas d'autre. Les events disparaissent au bout d'une heure environ.
- Une adresse lue dans un fichier de configuration ou un Secret ne donne pas de lien.
- Ouvrir un de ces écrans démarre les watch qui manquent (Services, Ingress, HTTPRoutes, Events).
