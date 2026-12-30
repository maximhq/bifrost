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

## Complete license inventory (binary distributions)

Each gateway container image and each release binary ships with a generated `THIRD_PARTY_LICENSES.txt`. It lists every Go module compiled into that binary and every npm package in the dashboard's production dependency tree, with versions and the license and notice files each one distributes. In the container images it is at `/licenses/THIRD_PARTY_LICENSES.txt`, beside `LICENSE` and this file. For release binaries it is published beside the binary for each platform.

The Linux release binaries are linked statically and contain portions of the GNU C Library (glibc), which is covered by the GNU Lesser General Public License, version 2.1. Their inventory carries that notice, the license text, glibc's own copyright notices, and where to get the library source for relinking. The container images link musl instead, under the MIT license, and their inventory carries its notice.

The file is produced at build time by `transports/third-party-licenses.sh` and `ui/scripts/thirdPartyLicenses.mjs`, from the dependency set of the binary being built, so it is not checked in.
