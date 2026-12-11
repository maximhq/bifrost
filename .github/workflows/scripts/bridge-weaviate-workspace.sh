#!/usr/bin/env bash
# Points the workspace's github.com/weaviate/weaviate at v1.41.1 while any
# module still pins an older one. Run from the repo root after go.work exists
# (and after `go work sync`, so no go.mod changes).
#
# The local framework uses weaviate-go-client v6, which imports Weaviate's gRPC
# protocol package from its own module. Modules that still require a published
# framework built on client v5 also require github.com/weaviate/weaviate below
# v1.41, which bundles the same package, so a workspace build finds it in two
# modules and fails with "ambiguous import". From v1.41 the protocol lives in
# its own module; v1.41.1 requires it as v0.0.0 through a local replace, which
# only applies inside Weaviate's own repo, so that version is pinned here too.
# Once no module pins a pre-1.41 Weaviate this does nothing.
set -euo pipefail

if [ ! -f go.work ]; then
  echo "bridge-weaviate-workspace: no go.work in $(pwd)" >&2
  exit 1
fi

# shellcheck disable=SC2046
if grep -qsE 'github.com/weaviate/weaviate v1\.([0-9]|[1-3][0-9]|40)\.' $(go work edit -json | sed -n 's/.*"DiskPath": "\(.*\)".*/\1\/go.mod/p'); then
  echo "Bridging pre-1.41 Weaviate pins to v1.41.1 in go.work"
  go work edit \
    -replace=github.com/weaviate/weaviate=github.com/weaviate/weaviate@v1.41.1 \
    -replace=github.com/weaviate/weaviate/grpc/generated/protocol@v0.0.0=github.com/weaviate/weaviate/grpc/generated/protocol@v0.0.0-20260910114322-ea6fe86ddafd
fi
