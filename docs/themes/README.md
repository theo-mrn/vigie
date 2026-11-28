# Themes

Vigie ships three built-in themes: `dark`, `light` and `high-contrast`
(`auto` picks dark or light from the terminal background). A theme file
changes any color of one of them:

```yaml
# ~/.config/vigie/config.yaml
ui:
  theme: ~/.config/vigie/themes/nord.yaml   # a path: anything with a / or ending in .yaml/.yml
```

Two examples live next to this file: [`nord.yaml`](nord.yaml) and
[`solarized-light.yaml`](solarized-light.yaml).

## Format

```yaml
name: nord            # shown in the "Theme: next" toast (default: the file name)
extends: dark         # dark | light | high-contrast (default: dark)
colors:               # semantic roles; unset roles keep the extended theme's value
  accent: "#88C0D0"   # hex: #RRGGBB or #RGB
  ok: 108             # ANSI 256 index (0-255)
  bad: brightRed      # one of the 16 named colors
  surface: none       # the terminal's default color (also: default)
  warn: { color: "#EBCB8B", ansi: yellow }   # explicit 16-color fallback
  logSources: ["#88C0D0", "#B48EAD"]         # 1 to 6 colors, cycled
```

Named colors: `black red green yellow blue magenta cyan white` and their
`bright` variants (`brightRed`, `bright-red`, `bright_red`…); `gray`/`grey`
is bright black. Case does not matter.

Colors are adapted to the terminal: true color as written, the nearest of
256 colors, or of the 16 ANSI colors (the `ansi` fallback when given;
otherwise the nearest one). With `NO_COLOR`, no color is used at all, so
meaning never depends on color alone: every status also has a glyph and a
word.

## Roles

| Role | Used for |
| --- | --- |
| `fg` | default text |
| `muted` | secondary text: labels, column titles, help descriptions |
| `faint` | tertiary text: hints, counters, placeholders |
| `emphasis` | emphasized values (bold when unset) |
| `accent` | titles, keys, links, focus marks, sparklines, the dragged split border |
| `code` | literal values: images, IPs, selectors |
| `border` | panel borders |
| `borderFocus` | border of the focused panel and of dialogs |
| `ok` | healthy: Running, Ready, Bound |
| `warn` | transient or degraded: Pending, usage from 80% of a limit |
| `bad` | problems: CrashLoopBackOff, Failed, critical findings, usage from 95% of a limit |
| `done` | finished: Completed, Succeeded |
| `selection` | background of the selected row |
| `selectionFg` | text of the selected row |
| `selectionDim` | background of the selection in unfocused panels and of marked rows |
| `header` | background of the header line |
| `headerFg` | text of the header line |
| `prodBanner` | header background on protected (production) contexts |
| `prodBannerFg` | header text on protected contexts |
| `surface` | background of dialogs, palette and toasts |
| `surfaceFg` | text on surfaces |
| `canvas` | background of the main area (flat themes; `none` keeps the terminal's) |
| `sunken` | background of the header, sidebar and bottom bars |
| `raised` | background of secondary panels: details |
| `keycap` | background of keys in the help bar |
| `match` | fuzzy-match highlights |
| `yamlKey` | YAML keys |
| `yamlString` | YAML strings |
| `yamlNumber` | YAML numbers |
| `yamlBool` | YAML booleans and null |
| `yamlComment` | YAML comments |
| `logSources` | 1 to 6 distinct colors for log source prefixes (no health meaning) |

Keep `ok`, `warn` and `bad` clearly apart, and check contrast against
`selection` and `surface`: a selected CrashLoopBackOff row must stay
readable.

## Errors and reloading

A theme file is validated when Vigie starts. Unknown keys and roles, bad
colors and out-of-range values are reported with their line (and a
suggestion for typos):

```
theme nord.yaml:7: colors.acent: unknown role (did you mean accent?)
```

On error, Vigie starts with the built-in theme and shows the message in a
toast. While Vigie runs, saving the file reloads it within two seconds; an
invalid edit keeps the current colors and says why. The palette command
"Theme: next" cycles through your theme and the built-in ones.
