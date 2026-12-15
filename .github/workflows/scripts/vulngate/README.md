# Release vulnerability gate

The `vuln-gate` job of `release-pipeline.yml` fails a gateway release when the
shipped `bifrost-http` code can reach a function with a known vulnerability.
No binary, image, signature or `transports/v<version>` tag is published unless
the gate succeeded.

## What is scanned

- The commit `vuln-gate-commit` resolves with `resolve-scan-commit.sh`: the
  commit `bifrost-http-prep` left, or the branch tip for a docker-only release
  (any other prep result is an error). The binary builders and the release
  tag use that commit. The docker builders build the later release commit,
  checked out by `checkout-release-commit.sh`, which stops the build when
  anything the image build reads differs from the scanned commit's: all of
  `transports/` (its Dockerfiles included) and the repository `.dockerignore`.
  Only `transports/changelog.md` (cleared by the release's changelog commit),
  `transports/version` and `transports/bifrost-http/ui` (which the Dockerfiles
  replace with their own UI build stage) are not compared.
- `transports/bifrost-http`, from `transports`, with `GOWORK=off`: the module
  graph the release builds.
- Every configuration the release ships, with the release's C compilers (the
  scan table in `run-vuln-gate.sh`): on the x86 leg linux/amd64 with the binary
  tags and with the image tags, darwin/amd64, darwin/arm64 and windows/amd64;
  on the arm64 leg linux/arm64 with both tag sets.
- Forked dependencies: a dependency the selected module graph replaces with a
  different module is checked against the advisories of its upstream version,
  which the scanner cannot match on its own. That version is the one the graph
  selects for the upstream path (its `require`), so it must be the fork's real
  base: the upstream release the fork branched from. Each leg checks the forks
  once, on its first scan (`-forks`).
- One database for both: the scanner and the fork check read the public
  database (the tool passes it to govulncheck with `-db`; govulncheck reads no
  environment variable for it). `run-vuln-gate.sh` drops `GOVULNDB`.

A scan counts only when the root packages govulncheck reports are exactly the
packages `go list` resolves for the same settings. A scanner error, a database
error or a timeout fails the gate.

`check-vuln-gate.sh` (run by `workflow-lint.yml`) keeps the wiring true: every
job of the release workflow is classified as publishing the gateway or not,
every publisher needs the gate's success, each leg runs on its build's runner
with its build's compilers, the scan's directory, cgo, GOOS, tags and package
are fixed, and the Dockerfiles' Go version and tags are covered by the scan
table.

## Policy

`transports/vulnallow.txt` lists accepted advisories, one per line:
`<advisory ID> <expiry YYYY-MM-DD> <reason>`. An entry accepts its advisory
through its expiry date (UTC). Prefer raising the dependency; the reason must
be true for the gateway.

## Run it locally

From the repository root, on a release commit (one whose `transports/go.mod`
builds with `GOWORK=off`):

```bash
mkdir -p transports/bifrost-http/ui && touch transports/bifrost-http/ui/.placeholder
VULN_GATE_CGO=0 ./.github/workflows/scripts/run-vuln-gate.sh arm64
```

`GOVULNDB=<url>` points both halves at another copy of the database when the
tool runs by hand. `VULN_GATE_CGO=0` scans with cgo off, for a machine without the release's C
compilers. The release scans with cgo on: each gate leg first installs the
compilers with the installer its build job uses on the same runner, and the
script installs the pinned scanner once and passes it with `-scanner`. The scan
itself needs Go and those compilers; it needs neither git nor make. To scan one
configuration by hand:

```bash
cd .github/workflows/scripts/vulngate && GOWORK=off go build -o /tmp/vulngate . && cd -
cd transports && GOOS=linux /tmp/vulngate -allow vulnallow.txt -tags sqlite_static -goarch amd64 ./bifrost-http
```

`-json <report>` checks a saved `govulncheck -format json` report instead of
running the scanner. It still runs `go list` to resolve the packages the report
must cover, and the fork check unless `-forks=false` is given.

## When it fails

- **BLOCKING `<advisory>`**: raise the dependency to the fixed version, or add
  a dated entry with a true reason to `transports/vulnallow.txt`.
- **Database or network error**: re-run the failed `vuln-gate` job. It scans
  the same commit.
- **The image build input under `transports/` differs** in a docker builder:
  a commit touching any file under `transports/` other than the changelog,
  the version file and the UI (a schema, a Dockerfile, Go source) landed
  after the scan. All four image builds stop, after the binaries and the
  release tag are already published. This is the expected recovery path:
  start a new run of the release. With the gateway version already released,
  it is a docker-only release, so the gate scans the branch tip and the images
  are built from it. Re-running the failed jobs reuses the same two commits
  and fails again.

## Moving the scanner version

The pinned govulncheck is `govulncheckVersion` in `scan.go`; `run-vuln-gate.sh`
reads it from there. Raise it in one change, to a release at least 7 days old,
and run `GOWORK=off go test ./...` here.
