# Kit d'équipe

Tout ce qu'il faut pour qu'une équipe démarre avec la même configuration et les mêmes plugins, épinglés et signés. Placez ces fichiers dans un dépôt de l'équipe (par exemple `platform/vigie/`).

| Fichier | Rôle |
|---|---|
| [`config.yaml`](config.yaml) | Contextes de production protégés, staging en lecture seule, registres autorisés, plugins signés obligatoires. |
| [`rules/team.yaml`](rules/team.yaml) | Règles d'équipe en CEL, lues par `security.ruleFiles`. |
| `plugins.lock` | À produire une fois (ci-dessous) : les plugins de l'équipe, avec leurs empreintes et leurs permissions. |

## 1. Adapter la configuration

Changez les motifs de contextes et les registres, puis vérifiez le fichier et ses règles :

```sh
vigie config validate config.yaml
```

## 2. Produire le `plugins.lock`

Une seule personne le fait, dans un dossier de configuration vide pour ne pas y mêler ses propres plugins :

```sh
export XDG_CONFIG_HOME=$(mktemp -d) XDG_DATA_HOME=$(mktemp -d)
mkdir -p "$XDG_CONFIG_HOME/vigie" && cp -R config.yaml rules "$XDG_CONFIG_HOME/vigie/"
vigie plugin install github.com/acme/vigie-argo@v1.2.0 # une fois par plugin choisi
cp "$XDG_CONFIG_HOME/vigie/plugins.lock" .
```

Chaque installation vérifie la signature du workflow de release et affiche les permissions demandées : relisez-les avant d'accepter, c'est cet accord que le lock transmet à l'équipe. Commitez ensuite `plugins.lock` à côté de `config.yaml`.

## 3. Installer chez chacun

```sh
mkdir -p "$(dirname "$(vigie config path)")" && cp -R config.yaml rules "$(dirname "$(vigie config path)")/"
vigie plugin sync plugins.lock
```

`sync` installe chaque plugin, vérifie que son contenu correspond aux empreintes du lock (quel que soit le système de celui qui l'a écrit) et présente les permissions de chacun pour accord. Pour vérifier sans rien changer, par exemple dans une CI : `vigie plugin sync plugins.lock --check`.

## 4. Mettre à jour

Pour passer un plugin à une nouvelle version, la personne qui tient le lock réinstalle la version voulue dans le même dossier, relit les nouvelles permissions éventuelles, puis commite le lock. Chacun relance `vigie plugin sync` : seules les nouvelles permissions lui sont demandées.

Voir aussi [plugins.md](../../docs/plugins.md#le-fichier-pluginslock-équipes) et [configuration.md](../../docs/configuration.md).
