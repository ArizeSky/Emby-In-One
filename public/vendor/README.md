# Vendored panel assets

The admin panel loads **nothing** from a third-party origin. Everything it needs is
in this directory, which is why `middleware.go`'s `adminPanelCSP` can list no remote
source and no `'unsafe-inline'`.

| File | Version | License | Upstream |
|---|---|---|---|
| `vue.global.prod.js` | 3.5.48 | MIT | `https://registry.npmjs.org/vue/-/vue-3.5.48.tgz` → `package/dist/vue.global.prod.js` |
| `lucide.min.js` | 1.95.0 | ISC + MIT (Feather) | `https://registry.npmjs.org/lucide/-/lucide-1.95.0.tgz` → `package/dist/umd/lucide.min.js` |
| `tailwind.css` | built by tailwindcss 3.4.17 | MIT | generated — see below |
| `inter.css` | — | — | generated — see below |
| `inter-latin.woff2` | Inter v20 | SIL OFL 1.1 | `https://fonts.gstatic.com/s/inter/v20/…` |

For Vue and Lucide, verify the tarball against the npm version metadata's
`dist.integrity` (SHA-512) before extracting the production builds. The
SHA-256 hashes of the shipped files are:

- `vue.global.prod.js` — `9cbaaaee9dbf12051365b6564302bf263ba9bb1779a00ec4947e70e4521fde8e`
- `lucide.min.js` — `c7f37b14bd0550cc9dc555775699751ec33bbfe7b584508e1aa851300521dbdd`

These files are embedded into the binary (`public/embed.go`), so the panel works
without any of them being present on disk at run time.

## Regenerating

The Web player also uses local assets under `web/`: libmedia 1.3.1 (LGPL-3.0;
see `web/libmedia/README.md`), JASSUB 1.7.17 (MIT wrapper; dependency notices in
`web/JASSUB-COPYRIGHT.txt`) and Noto Sans SC Regular (SIL OFL 1.1;
`web/NotoSansCJK-LICENSE.txt`). The JASSUB UMD and worker/WASM files come from
`https://unpkg.com/jassub@1.7.17/dist/`. The old worker's trailing NUL padding
caused a JavaScript syntax error; the refreshed pinned distribution parses.

The subtitle fallback font comes from
`https://github.com/notofonts/noto-cjk/blob/main/Sans/SubsetOTF/SC/NotoSansSC-Regular.otf`,
SHA-256 `faa6c9df652116dde789d351359f3d7e5d2285a2b2a1f04a2d7244df706d5ea9`.
It is fetched locally only when external ASS is selected. Fonts and workers do
not make requests to third-party origins. Unused FFmpeg resources are retired.

```bash
npm run build:icons     # icons the admin panel uses, from vendor/lucide.min.js -> ../admin-icons.js
npm run build:panel     # assets/panel.css + admin and public/web sources -> vendor/tailwind.css
```

`tailwind.css` is **committed**, so running the panel never needs a build step —
changing a class in the admin or Web client does. `assets/panel.css` is the
input: it holds the `@tailwind` directives plus the panel's own rules, which used to
live in an inline `<style>` block in `admin.html` (they had to move out for
`style-src 'self'` to be legal).

## Updating a library

Download the pinned file, replace it here, then check the panel still works in a
browser. Two things to keep in mind:

- The `Content-Security-Policy` in `internal/backend/middleware.go` and the page
  markup are asserted by the maintainers' regression tests. They fail if
  `admin.html` starts loading anything from another origin, gains an inline
  `<script>`/`<style>`/`style=`/`on*=`, or if a vendored file is served with a MIME
  type `X-Content-Type-Options: nosniff` would reject.
- `vue.global.prod.js` is the build **with** the template compiler, which is what
  the panel needs (it mounts an in-DOM template) and why the CSP keeps
  `'unsafe-eval'`. Switching to `vue.runtime.global.prod.js` would require
  precompiling the template and is a separate change.
- Inter is a variable font: Google serves the **same** file for every weight, so one
  `inter-latin.woff2` covers 300–700 via `font-weight: 300 700`. Only the latin
  subset is vendored — the panel is a Chinese UI and Inter has no CJK glyphs, so the
  rest falls through to the system font.

## Production bundle license notices

### Vue

```text
The MIT License (MIT)

Copyright (c) 2018-present, Yuxi (Evan) You

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
```

### Lucide

```text
ISC License

Copyright (c) 2026 Lucide Icons and Contributors

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.

---

The following Lucide icons are derived from the Feather project:

airplay, alert-circle, alert-octagon, alert-triangle, aperture, arrow-down-circle, arrow-down-left, arrow-down-right, arrow-down, arrow-left-circle, arrow-left, arrow-right-circle, arrow-right, arrow-up-circle, arrow-up-left, arrow-up-right, arrow-up, at-sign, calendar, cast, check, chevron-down, chevron-left, chevron-right, chevron-up, chevrons-down, chevrons-left, chevrons-right, chevrons-up, circle, clipboard, clock, code, columns, command, compass, corner-down-left, corner-down-right, corner-left-down, corner-left-up, corner-right-down, corner-right-up, corner-up-left, corner-up-right, crosshair, database, divide-circle, divide-square, dollar-sign, download, external-link, feather, frown, hash, headphones, help-circle, info, italic, key, layout, life-buoy, link-2, link, loader, lock, log-in, log-out, maximize, meh, minimize, minimize-2, minus-circle, minus-square, minus, monitor, moon, more-horizontal, more-vertical, move, music, navigation-2, navigation, octagon, pause-circle, percent, plus-circle, plus-square, plus, power, radio, rss, search, server, share, shopping-bag, sidebar, smartphone, smile, square, table-2, tablet, target, terminal, trash-2, trash, triangle, tv, type, upload, x-circle, x-octagon, x-square, x, zoom-in, zoom-out

The MIT License (MIT) (for the icons listed above)

Copyright (c) 2013-present Cole Bemis

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```
