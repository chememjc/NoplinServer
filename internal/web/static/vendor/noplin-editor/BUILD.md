# noplin-editor.min.js — build provenance

`noplin-editor.min.js` is a first-party CodeMirror 6 bundle (the live-preview
markdown editor exposed as `window.NoplinEditor`). It is built offline and
committed, so `make build` and the running server never need node. The server
binary embeds this directory via `go:embed` like every other static asset.

## Rebuilding

```sh
cd tools/noplin-editor
npm ci          # uses the committed package-lock.json
npm run build   # esbuild → internal/web/static/vendor/noplin-editor/noplin-editor.min.js
```

Or `make editor` from the repo root (skips with a notice when node is absent).

Built with: node v20.19.5, npm 10.8.2, esbuild 0.25.12
Command: `esbuild src/index.js --bundle --minify --format=iife
          --global-name=NoplinEditor --outfile=.../noplin-editor.min.js`

## Bundled dependencies (from package-lock.json)

All MIT licensed:

| package | version |
|---|---|
| @codemirror/autocomplete | 6.20.3 |
| @codemirror/commands | 6.10.4 |
| @codemirror/lang-css | 6.3.1 |
| @codemirror/lang-html | 6.4.11 |
| @codemirror/lang-javascript | 6.2.5 |
| @codemirror/lang-markdown | 6.5.1 |
| @codemirror/language | 6.12.4 |
| @codemirror/lint | 6.9.7 |
| @codemirror/state | 6.7.1 |
| @codemirror/view | 6.43.6 |
| @lezer/common | 1.5.2 |
| @lezer/css | 1.3.4 |
| @lezer/highlight | 1.2.3 |
| @lezer/html | 1.3.13 |
| @lezer/javascript | 1.5.4 |
| @lezer/lr | 1.4.10 |
| @lezer/markdown | 1.7.2 |
| @marijn/find-cluster-break | 1.0.3 |
| crelt | 1.0.7 |
| style-mod | 4.1.3 |
| w3c-keyname | 2.2.8 |

(`lang-css`/`lang-html`/`lang-javascript`/`autocomplete`/`lint` arrive
transitively via `@codemirror/lang-markdown`'s HTML-in-markdown support.
`@codemirror/language-data` is deliberately NOT included — it would inline
every language grammar; fenced-code *source* stays monospace in the editor,
and the rendered widget uses highlight.js instead.)

`noplin-editor.css` (hand-written, this directory) carries the editor chrome;
the bundle injects its own structural styles at runtime via style-mod, which
is why the authed CSP keeps `style-src 'unsafe-inline'`.
