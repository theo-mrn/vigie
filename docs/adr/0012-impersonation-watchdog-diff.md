# ADR 0012 — Impersonation, watchdog et comparaison de contextes

- Statut : accepté
- Date : 2026-12-20

## Contexte

Jusqu'ici, une session Vigie correspondait à un contexte et à une identité. La v0.4.0 ajoute trois usages qui cassent cette égalité : voir le cluster sous une autre identité, surveiller des contextes qu'on ne regarde pas, et comparer deux contextes.

## Décision

1. **L'impersonation est une session à part**, en lecture seule sans option pour le changer. Tout ce qui agit sur le contexte impersonné passe par `Engine.sessionFor` : actions, métriques et plugins. Aucun appelant ne va chercher la session réelle lui-même. La lecture seule couvre aussi les actions qui ne font qu'*amorcer* une écriture (`WriteIntent`, comme edit).
2. **Elle ne vaut que pour son contexte.** Le watchdog et l'autre côté d'un `:diff` gardent l'identité réelle : l'identité impersonnée n'a pas de sens sur un autre cluster.
3. **Le watchdog réutilise le détecteur de problèmes**, pas un contrôle de santé simplifié : l'alerte d'un contexte épinglé et le tiroir de ce contexte disent la même chose. Le prix est un jeu de watch par contexte, d'où la limite à 5.
4. **L'alerte porte sur une transition.** La première lecture complète sert de référence. Une lecture incomplète (cache pas encore synchronisé) n'alerte jamais et n'efface pas la référence.
5. **`:diff` lit les API servers directement**, sans passer par le cache. Le cache peut être partiel ou pas encore synchronisé, et un objet absent du cache passerait pour absent du cluster. Pour la même raison, un type illisible (RBAC) est listé comme non comparé.
6. **Les Secrets sont exclus de `:diff`** : leurs valeurs ne quittent jamais l'API server sans révélation explicite, et comparer les seules clés serait trompeur.
7. **L'exposition est calculée à la demande.** Pour les combinaisons toxiques, elle ne l'est que pour les workloads qui portent déjà un facteur aggravant : c'est la partie coûteuse sur un grand cluster.

## Conséquences

- Un nouveau point d'entrée du moteur qui parle au cluster doit utiliser `sessionFor`. `TestImpersonationCoversActionsAndPlugins` couvre les actions et les plugins.
- L'exposition ignore les politiques propres aux CNI et tout ce qui est hors du cluster. L'interface et la documentation le disent.
- La sonnerie passe par bubbletea (`tea.Raw`) : la sortie d'erreur est redirigée vers le journal interne.
