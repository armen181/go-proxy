# Vendored: xterm.js

Used by the Remote PCs browser terminal. Copied unmodified from the npm
packages below; the tarball sha512 matched the registry's `dist.integrity`.

| Package | Version | License | Tarball sha512 (npm integrity) |
|---|---|---|---|
| @xterm/xterm | 5.5.0 | MIT | sha512-hqJHYaQb5OptNunnyAnkHyM8aCjZ1MEIDTQu1iIbbTD/xops91NB5yq1ZK/dC2JDbVWtF23zUtl9JE2NqwT87A== |
| @xterm/addon-fit | 0.10.0 | MIT | sha512-UFYkDm4HUahf2lnEyHvio51TNGiLK66mqP2JoATy7hRZeXaGMRDr00JiSF7m63vR5WKATF605yEggJKsw0JpMQ== |

Files: `xterm.js` and `xterm.css` (from @xterm/xterm `lib/` and `css/`),
`addon-fit.js` (from @xterm/addon-fit `lib/`), and each package's LICENSE.
Both are UMD bundles: they define `window.Terminal` and `window.FitAddon.FitAddon`.
