# ADR 0009 — Interface à plat et barre latérale

- Statut : accepté
- Date : 2026-12-03

## Contexte

La première interface reprenait la structure de k9s : des cadres autour de chaque panneau, un fil d'Ariane en texte, la navigation entre types par commande (`:deploy`). À l'usage, l'écran ressemblait à « un k9s revu », sans identité visuelle propre. L'objectif de Vigie est aussi d'être agréable à regarder, dans les limites d'un terminal.

## Décision

1. **Thème « nuit profonde » par défaut** (`dark`) : des fonds bleu-noir en couches, un seul accent bleu, et des couleurs de statut désaturées.
   *Amendement (2026-12-05)* : la palette « nuit profonde » est remplacée par « graphite » : des fonds anthracite neutres, sans teinte bleue, un seul accent menthe (`#5FC9B9`) et les mêmes couleurs de statut désaturées. Les rôles et les couches ne changent pas.
2. **Rendu à plat** : `panel.Render` dessine les panneaux sans bordure quand le thème est `Flat` :
   - une ligne de titre, le corps, une ligne de pied ;
   - un trait d'accent sur le bord gauche du panneau qui a le clavier.
   - La géométrie reste celle d'une boîte (`panel.Inner` inchangé) : les vues n'ont pas changé.
3. **Fonds en couches** :
   - trois couches : `canvas` pour la zone principale, `sunken` pour l'en-tête, la barre latérale, le tiroir et les barres, `raised` pour le panneau de détail ;
   - `Theme.Paint` pose une couche sous un bloc déjà stylé. Elle rétablit la couche (fond et couleur du texte) après chaque reset SGR, donc les styles internes gardent leurs couleurs et leurs propres fonds (la sélection) ;
   - le texte non stylé prend la couleur du thème, pas celle du terminal.
4. **Accessibilité d'abord** : le thème `high-contrast` et les profils à 16 couleurs ou moins ne sont pas `Flat` et gardent les cadres. En mode ASCII, les traits de focus deviennent `|` et `>`.
5. **Barre latérale** (`views.Sidebar`, dès 110 colonnes).
   *Amendement (2026-12-22)* : retirée, sans remplacement. La zone principale prend toute la largeur et la navigation se fait au clavier (`:` et `Ctrl+K`). Les touches `b` et `B` sont libérées. La décision d'origine était :
   - les types par section, plus Problems et Security en tête ;
   - pour chaque type, son nombre via `Engine.Count`. `Cache.Count` lit un informer déjà synchronisé et n'en démarre jamais : les compteurs ne coûtent aucun appel API. Un type jamais ouvert n'a pas de nombre ;
   - le symbole du problème le plus grave du type, tiré du rapport de problèmes déjà calculé ;
   - `b` lui donne le clavier, `B` la masque, et un clic ouvre une entrée.
6. **Détails visuels** :
   - l'en-tête montre le logo en pastille, le contexte, le namespace et le fil d'Ariane, avec la dernière vue en évidence ;
   - l'onglet actif est une pastille ;
   - la barre d'aide montre les touches en « keycaps » ;
   - par défaut, le panneau de détail garde 54 colonnes (55 % pour la liste) pour que ses onglets tiennent.

## Conséquences

- Toutes les captures de référence ont changé. Les tests utilisent un terminal de 144 colonnes : une zone principale de 120 colonnes à côté de la barre latérale.
- Les fichiers de thème gagnent les rôles `canvas`, `sunken`, `raised` et `keycap`. Un thème qui étend `high-contrast` reste encadré.
- Peindre les fonds ajoute une passe sur chaque ligne à chaque image (des remplacements de chaînes). Ce coût est négligeable devant le rendu des cellules.
