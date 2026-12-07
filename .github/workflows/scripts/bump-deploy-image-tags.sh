#!/usr/bin/env bash
# Pins the deploy templates and examples to a freshly released transport version.
#
# render.yaml (Render Blueprint), .do/deploy.template.yaml (DigitalOcean App
# Platform), deploy/heroku/Dockerfile (Heroku container build), deploy/image-tag
# (the tag the deploy scripts use for a first deploy), deploy/fly/fly.toml, the
# two Kubernetes ingress example values files, the nginx compose example and
# the commented `# image_tag = "vX.Y.Z"` line of the Terraform examples'
# terraform.tfvars.example files pin the tag. The Railway template and the
# Koyeb button track :latest and need nothing here. A listed file that does not
# exist on the branch the bump runs on is skipped with a notice.
#
# Only stable versions are pinned, matching create-docker-manifest.sh which
# only moves the :latest tag for stable versions.
set -euo pipefail

VERSION="${1:-}"
if [ -z "$VERSION" ]; then
  echo "Usage: $0 <version>" >&2
  echo "Example: $0 2.5.0" >&2
  exit 1
fi

if [[ "$VERSION" == *-* ]]; then
  echo "Prerelease $VERSION: leaving deploy templates on the previous stable tag"
  exit 0
fi

TAG="v$VERSION"
FILES=(render.yaml .do/deploy.template.yaml deploy/heroku/Dockerfile deploy/image-tag deploy/fly/fly.toml examples/k8s/examples/values-ingress-named.yaml examples/k8s/examples/values-ingress-legacy.yaml examples/configs/withnginxreverseproxy/docker-compose.yml terraform/examples/aws-ecs/terraform.tfvars.example terraform/examples/aws-ecs-postgres/terraform.tfvars.example terraform/examples/aws-eks-postgres/terraform.tfvars.example terraform/examples/azure-aci-postgres/terraform.tfvars.example terraform/examples/azure-aks/terraform.tfvars.example terraform/examples/azure-aks-postgres/terraform.tfvars.example terraform/examples/gcp-cloud-run-postgres/terraform.tfvars.example terraform/examples/gcp-gke/terraform.tfvars.example terraform/examples/gcp-gke-postgres/terraform.tfvars.example terraform/examples/kubernetes/terraform.tfvars.example)
CHANGED=()

for file in "${FILES[@]}"; do
  if [ ! -e "$file" ]; then
    echo "::notice::$file does not exist on this branch; skipping"
    continue
  fi
  if ! grep -qE 'maximhq/bifrost:v[0-9][0-9A-Za-z.+-]*|^ *tag: v[0-9][0-9A-Za-z.+-]*|^v[0-9][0-9A-Za-z.+-]*$|^# *image_tag *= *"v[0-9][0-9A-Za-z.+-]*"' "$file"; then
    echo "::warning::$file has no pinned maximhq/bifrost tag; skipping"
    continue
  fi
  # Exact tag only: a pinned prerelease such as v2.5.0-rc1 must not count as
  # v2.5.0 being pinned, so escape the dots and require the tag to end here.
  # Covers the image reference form, the `tag:` field (DigitalOcean, the
  # Kubernetes values), the bare tag line of deploy/image-tag and the commented
  # image_tag line of the Terraform tfvars samples.
  if grep -qE "(maximhq/bifrost:|^ *tag: |^# *image_tag *= *\"|^)${TAG//./\\.}([^0-9A-Za-z.+-]|\$)" "$file"; then
    echo "$file already pins $TAG"
    continue
  fi
  # Extract the currently pinned version. If it is a newer stable release than
  # TAG, do not roll it back — a stale release re-run must not overwrite a newer
  # stable pin. Prerelease pins are always replaced by a stable release.
  CURRENT_PIN="$(sed -n -e 's/.*maximhq\/bifrost:v\([^ "]*\).*/\1/p' -e 's/^ *tag: v\([^ ]*\).*/\1/p' -e 's/^v\([0-9][0-9A-Za-z.+-]*\)$/\1/p' -e 's/^# *image_tag *= *"v\([^"]*\)".*/\1/p' "$file" | head -1)"
  if [ -n "$CURRENT_PIN" ] && [[ "$CURRENT_PIN" != *-* ]]; then
    # sort -V returns versions in ascending order; head -1 gives the smallest.
    # If VERSION sorts first (is the minimum), the current pin is newer → skip.
    OLDER="$(printf '%s\n%s\n' "$VERSION" "$CURRENT_PIN" | sort -V | head -1)"
    if [ "$OLDER" = "$VERSION" ]; then
      echo "$TAG is not newer than the current pin v$CURRENT_PIN in $file; skipping"
      continue
    fi
  fi
  # Write through a temp file: BSD sed treats "-i -E" as a backup suffix.
  sed -E "s#(maximhq/bifrost:)v[0-9][0-9A-Za-z.+-]*#\1$TAG#g; s#^( *tag: )v[0-9][0-9A-Za-z.+-]*#\1$TAG#; s#^v[0-9][0-9A-Za-z.+-]*\$#$TAG#; s|^(# *image_tag *= *\")v[0-9][0-9A-Za-z.+-]*|\1$TAG|" "$file" > "$file.tmp"
  mv "$file.tmp" "$file"
  CHANGED+=("$file")
  echo "Pinned $file to $TAG"
done

if [ "${#CHANGED[@]}" -eq 0 ]; then
  echo "Nothing to commit"
  exit 0
fi

CURRENT_BRANCH="$(git rev-parse --abbrev-ref HEAD)"
if [ "$CURRENT_BRANCH" = "HEAD" ]; then
  CURRENT_BRANCH="${GITHUB_REF_NAME:-main}"
fi

git add "${CHANGED[@]}"
git config user.name "github-actions[bot]"
git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
# --skip-ci in the first line is what this repository's workflows check to skip
# a rerun (see the check-skip jobs); GitHub's own [skip ci] marker is not used.
git commit -m "Pins one-click deploy templates to $TAG --skip-ci"

# Other release jobs push to this branch too. Rebase onto whatever landed in the
# meantime and retry, instead of failing the release after the image is out.
for attempt in 1 2 3 4 5; do
  git pull --rebase origin "$CURRENT_BRANCH"
  if git push origin "$CURRENT_BRANCH"; then
    exit 0
  fi
  echo "Push attempt $attempt failed, retrying"
  sleep $((attempt * 5))
done
echo "::error::Could not push the deploy template pin to $CURRENT_BRANCH after 5 attempts"
exit 1
