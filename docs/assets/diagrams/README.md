# Diagrams

All diagrams in this directory are paired `*-dark.svg` / `*-light.svg` assets generated from the HTML sources in [`src/`](src/).

## Regenerating SVGs

After editing any `src/<name>-{dark,light}.html` file, re-export the standalone SVGs and verify they match:

```sh
bun scripts/export-diagrams.mjs
bun scripts/export-diagrams.mjs --check
```

Do not hand-edit `*.svg` files directly; edit the source files under `src/` and re-run `scripts/export-diagrams.mjs`.
