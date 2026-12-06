# ADR 0011 — Plusieurs kubeconfigs, démarrage hors ligne

- Statut : accepté
- Date : 2026-12-04

## Contexte

Vigie lisait les kubeconfigs comme kubectl : `--kubeconfig`, sinon `$KUBECONFIG`, sinon `~/.kube/config`. Beaucoup d'utilisateurs rangent pourtant un fichier par cluster dans `~/.kube` (`wl-config`, `k3s.yaml`…) sans régler `$KUBECONFIG`. Ces clusters étaient invisibles dans Vigie.

Fusionner ces fichiers à la manière de kubectl serait dangereux. La fusion garde le premier élément d'un nom donné. Or k3s nomme son cluster, son utilisateur et son contexte `default` : deux fichiers k3s fusionnés enverraient les identifiants de l'un au serveur de l'autre.

Par ailleurs, quand le cluster du contexte courant ne répondait pas, Vigie s'arrêtait au démarrage. Impossible alors de passer à un autre cluster.

## Décision

1. **Découverte** : sans `--kubeconfig` ni `$KUBECONFIG`, Vigie lit `~/.kube/config` puis les fichiers qui correspondent à `cluster.DefaultKubeconfigGlobs` : `~/.kube/*config`, `*.yaml`, `*.yml`, `*.kubeconfig`, `configs/*` et `config.d/*`. Sont ignorés :
   - les fichiers cachés ;
   - les fichiers de plus de 4 Mio ;
   - les fichiers qui ne sont pas des kubeconfigs ou n'ont aucun contexte ;
   - les fichiers déjà lus comme kubeconfig principal.
   Les sauvegardes usuelles (`config.backup-…`, `config.bak`) ne correspondent à aucun motif.
2. **Isolation** : chaque fichier découvert est chargé seul, et ses contextes se résolvent dans ce seul fichier (`clientcmd` avec `ExplicitPath`). Le kubeconfig principal garde la fusion kubectl entre les fichiers de `$KUBECONFIG`.
3. **Noms** : un contexte découvert garde son nom s'il est libre, sinon il devient `<nom>@<fichier>`. Ce nom sert partout : `--context`, la section `contexts:` de la configuration et la palette. `ContextInfo.Source` donne le fichier d'origine, et le sélecteur l'affiche.
4. **`$KUBECONFIG` reste un choix explicite** : s'il est défini, rien n'est découvert, comme avec kubectl. Seule exception : `kubeconfig.paths` dans la configuration. `kubeconfig.discover: false` coupe la découverte.
5. **Démarrage hors ligne** (`engine.Options.StartOffline`, activé pour l'interface uniquement) : si le contexte initial est injoignable, le moteur démarre sans session. `Session` renvoie `ErrNoSession` et en donne la cause, et l'interface affiche son écran « No active Kubernetes session » avec la raison ; `c` choisit un autre contexte. `vigie problems` échoue toujours franchement, pour les scripts.
6. **Le chemin principal suit `$HOME`** au moment du chargement. clientcmd le fige au démarrage du processus, ce qui faisait lire le vrai `~/.kube/config` par les tests.

## Conséquences

- Les commandes T1 et les plugins dotés de la permission `kubeconfig` reçoivent toujours le kubeconfig principal. Un outil externe lancé sur un contexte découvert doit recevoir ce fichier explicitement. C'est documenté dans configuration.md.
- Vigie ne modifie jamais un kubeconfig ni le `current-context` de kubectl.
- `make install` installe le binaire dans `~/.local/bin`, et `vigie .` est accepté comme `vigie`.
