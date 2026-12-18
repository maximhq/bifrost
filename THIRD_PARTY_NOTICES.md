# Third-Party Notices

Bifrost is licensed under the [Apache License, Version 2.0](LICENSE). This file lists third-party components with license terms beyond the common MIT/BSD/Apache-2.0 permissive set — specifically, code carrying Mozilla Public License 2.0 (MPL-2.0) terms — along with third-party source code and assets (such as fonts) embedded directly in this repository. All components below are used unmodified and combined as a "Larger Work" per MPL-2.0 Section 3.3; no Bifrost source files are themselves MPL-licensed.

This file does not enumerate the full dependency tree (see `go.sum` / `package-lock.json` in each module for that) — only the entries that need attribution beyond what those permissive licenses require.

## Embedded source code

### `framework/migrator/migrator.go`

Portions of this file are derived from [go-gormigrate/gormigrate](https://github.com/go-gormigrate/gormigrate).

```
MIT License
Copyright (c) 2016 Andrey Nering
```

Full license text is preserved in the file's header comment.

## Embedded assets

### Geist and Geist Mono fonts (`ui/public/static/fonts/`)

The `Geist-*.woff2` and `GeistMono-*.woff2` files are bundled into the UI build that ships with Bifrost. They are licensed under the SIL Open Font License, Version 1.1 (OFL-1.1). The fonts are redistributed unmodified, and the full license text sits beside them in `ui/public/static/fonts/OFL.txt`. Source: https://github.com/vercel/geist-font

```
Copyright 2024 The Geist Project Authors (https://github.com/vercel/geist-font.git)
```

## JavaScript code mode engine (compiled into the binary)

The gateway links the JavaScript engine that runs JavaScript code mode scripts. Its notices are kept verbatim under `third_party/notices/` in this repository, and every Docker image ships them under `/licenses/third_party/notices/` with this index at `/licenses/THIRD_PARTY_NOTICES.md`. A standalone binary download carries no notice files; the notices for it are the ones in this repository at the release tag.

### `github.com/go-quickjs/go-quickjs`

Licensed under the MIT License (`third_party/notices/go-quickjs-LICENSE.txt`). Some of its files derive from other projects, which its NOTICE names (`third_party/notices/go-quickjs-NOTICE.txt`): QuickJS (MIT), fdlibm (SunPro notice) and Arm Optimized Routines (MIT) in `go-quickjs-FDLIBM_LICENSE.txt`, V8 (BSD-3-Clause) in `go-quickjs-V8_LICENSE.txt`, the Go programming language (BSD-3-Clause) in `go-quickjs-GO_LICENSE.txt`, Node.js (MIT) in `go-quickjs-NODE_LICENSE.txt`, and the Unicode Character Database (Unicode License v3) in `go-quickjs-UNICODE_LICENSE.txt`. Used unmodified as an upstream dependency. Source: https://github.com/go-quickjs/go-quickjs

### `github.com/go-quickjs/go-intl`

Locale data for the engine's `Intl` and date formatting, licensed under the Unicode License v3 (`third_party/notices/go-intl-LICENSE.txt`), whose copyright and permission notice must accompany copies of the data. Used unmodified as an upstream dependency. Source: https://github.com/go-quickjs/go-intl

## MPL-2.0 components — Go (compiled into the binary)

### `github.com/cyphar/filepath-securejoin`

Dual-licensed: most files are BSD-3-Clause; a subset of files (see the package's own `COPYING.md`) are MPL-2.0. Used unmodified as an upstream dependency. Source: https://github.com/cyphar/filepath-securejoin

### `github.com/philippgille/chromem-go`

Licensed under MPL-2.0. Backs Bifrost's embedded vector store (`framework/vectorstore/chromem.go`). Used unmodified as an upstream dependency. Source: https://github.com/philippgille/chromem-go

### `github.com/hashicorp/go-version`

Licensed under MPL-2.0. Copyright IBM Corp. Used unmodified as an upstream dependency. Source: https://github.com/hashicorp/go-version

## MPL-2.0 / dual-licensed components — npm (build tooling only, not shipped)

### `lightningcss`

Licensed under MPL-2.0. Pulled in transitively via `vite`/`tailwindcss` as a build-time devDependency — it runs during the UI build and is never bundled into the built output shipped to end users. Source: https://github.com/parcel-bundler/lightningcss

### `dompurify`

Dual-licensed `MPL-2.0 OR Apache-2.0`. Bifrost elects the **Apache-2.0** option; no MPL-2.0 obligations apply to Bifrost's use of this package. Source: https://github.com/cure53/DOMPurify

---

*This file covers MPL-2.0 attribution, embedded third-party source code and embedded assets only. It is not a complete open-source license inventory and is not a substitute for legal review.*
