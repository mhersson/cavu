# Browser palettes

Settings > This browser offers Copper (`copper`), Catppuccin (`catppuccin`),
Stratus (`stratus`), Ex Libris (`exlibris`) and Relay (`relay`), in that order.
The separate Theme control selects Light, Dark or System. Catppuccin uses
Latte for light and Mocha for dark. System follows the browser's color scheme
as it changes.

The browser stores the palette ID in `localStorage.palette` and an explicit
`light` or `dark` in `localStorage.theme`. System removes the theme key. Missing,
unrecognized or unreadable settings fall back independently to Stratus and
System. If storage is blocked, the controls still work for the current page.

Keep the initial paint in [look.js](../web/public/look.js) in sync with
[theme.ts](../web/src/theme/theme.ts), which supplies the picker and resolves
palette IDs for the app and development harness. Both set `data-palette` and
the resolved `data-theme` on the document root.

## Shared colors

The cross-app anchors below map to `--bg-dim`, `--bg0`, `--bg1`, `--fg`,
`--aqua` (the accent), `--grey0` and `--bg-visual` in
[tokens.css](../web/src/theme/tokens.css). Values are sRGB hex.

| Palette | Mode | Page | Surface | Raised | Text | Accent | Muted | Selection |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `copper` | light | `#f5f4f7` | `#ffffff` | `#f0eef3` | `#25232b` | `#a83d17` | `#68636f` | `#fbeee7` |
| `copper` | dark | `#17161b` | `#211f27` | `#2c2833` | `#f1eef5` | `#f2a17e` | `#b2aaba` | `#3e2a24` |
| `catppuccin` | light | `#dce0e8` | `#eff1f5` | `#e6e9ef` | `#4c4f69` | `#106a70` | `#585c74` | `#e6d9f4` |
| `catppuccin` | dark | `#181825` | `#1e1e2e` | `#313244` | `#cdd6f4` | `#94e2d5` | `#a2a8c1` | `#382a45` |
| `stratus` | light | `#f2f5fa` | `#ffffff` | `#f6f8fc` | `#132341` | `#184fd6` | `#586b87` | `#d5e5ff` |
| `stratus` | dark | `#0b1221` | `#131e32` | `#18263d` | `#edf3ff` | `#8fbaff` | `#a7b7d1` | `#284171` |
| `exlibris` | light | `#f5f5fb` | `#ffffff` | `#f1f0fb` | `#1c1b32` | `#6342be` | `#60617b` | `#ebeafe` |
| `exlibris` | dark | `#10121e` | `#191c2c` | `#22263b` | `#f4f3ff` | `#bba5ff` | `#9ea4c1` | `#2c3155` |
| `relay` | light | `#f4f5fb` | `#ffffff` | `#f7f8fd` | `#1a203e` | `#5940c9` | `#596481` | `#efedff` |
| `relay` | dark | `#0d1020` | `#171b32` | `#1d223c` | `#f4f4ff` | `#b6a3ff` | `#aab4d4` | `#2c2851` |

Danger, warning and success use `--red`, `--yellow` and `--green`. Information
and running tasks use `--blue` and `--purple`. Relay defines those last two
locally. Each palette maps the header, mesh and signal to the same CAVU
artwork. Check the white headings against the map as well as the text on
tinted badges when adjusting these colors.
