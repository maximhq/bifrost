#!/usr/bin/env bash
set -euo pipefail

# Release framework component
# Usage: ./release-framework.sh <version>

# Source Go utilities for exponential backoff
source "$(dirname "$0")/go-utils.sh"

# Making sure version is provided
if [ $# -ne 1 ]; then
  echo "Usage: $0 <version>" >&2
  exit 1
fi

VERSION_RAW="$1"
# Ensure leading 'v' for module/tag semver
if [[ "$VERSION_RAW" == v* ]]; then
  VERSION="$VERSION_RAW"
else
  VERSION="v$VERSION_RAW"
fi

TAG_NAME="framework/${VERSION}"

echo "📦 Releasing framework $VERSION..."

# Ensure we have the latest version
CURRENT_BRANCH="$(git rev-parse --abbrev-ref HEAD)"
if [ "$CURRENT_BRANCH" = "HEAD" ]; then
  # In detached HEAD state (common in CI), use GITHUB_REF_NAME or default to main
  CURRENT_BRANCH="${GITHUB_REF_NAME:-main}"
fi

# The workflow checked out the commit this release starts from (the earlier
# writers' release commit, or the approved commit). Nothing is pulled: the bump
# goes on top of that commit and is published only on top of it.
: "${RELEASE_START_SHA:?RELEASE_START_SHA is required (the commit this release starts from)}"
if [[ "$(git rev-parse HEAD)" != "$RELEASE_START_SHA" ]]; then
  echo "❌ Error: HEAD is not the release start commit $RELEASE_START_SHA"
  exit 1
fi

# Check for unexpected working-tree changes
if ! git diff --quiet; then
  echo "❌ Error: Unstaged changes detected in the checkout"
  git status --short
  exit 1
fi

if ! git diff --cached --quiet; then
  echo "❌ Error: Staged changes detected in the checkout (unexpected state)"
  git status --short
  exit 1
fi

# Fetching all tags
git fetch --tags >/dev/null 2>&1 || true

# Get core version from version file
CORE_VERSION="v$(tr -d '\n\r' < core/version)"


# Before starting the test, we need to update hello-word plugin core dependencies
echo "🔧 Updating hello-word plugin core dependencies..."
cd examples/plugins/hello-world
go_get_with_backoff "github.com/maximhq/bifrost/core@$CORE_VERSION"
go mod tidy
git add go.mod go.sum
cd ../../..

echo "🔧 Using core version: $CORE_VERSION"

# Update framework dependencies
echo "🔧 Updating framework dependencies..."
cd framework
go_get_with_backoff "github.com/maximhq/bifrost/core@$CORE_VERSION"
go mod tidy
git add go.mod go.sum

# Check if there are any changes to commit
git add go.mod go.sum


# Validate framework build
echo "🔨 Validating framework build..."
go build ./...
cd ..
echo "✅ Framework build validation successful"

# Check if there are any changes to commit
if ! git diff --cached --quiet; then
  git config user.name "github-actions[bot]"
  git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
  git commit -m "framework: bump core to $CORE_VERSION --skip-ci" -m "$("$(dirname "$0")/release-push-commit.sh" --trailer)"
else
  echo "No dependency changes detected; skipping commit."
fi
# Publishes the bump (if any) as a fast-forward of the start commit, fails when
# the branch moved after it, and writes sha= for the next writer. The tag below
# goes on the commit the branch now holds.
"$(dirname "$0")/release-push-commit.sh" "$RELEASE_START_SHA" "$CURRENT_BRANCH" >/dev/null
echo "🔧 Framework release commit: $(git rev-parse HEAD)"

# Capturing changelog
CHANGELOG_BODY=$(cat framework/changelog.md)
# Skip comments from changelog
CHANGELOG_BODY=$(echo "$CHANGELOG_BODY" | grep -v '^<!--' | grep -v '^-->')
# If changelog is empty, return error
if [ -z "$CHANGELOG_BODY" ]; then
  echo "❌ Changelog is empty"
  exit 1
fi
echo "📝 New changelog: $CHANGELOG_BODY"

# Finding previous tag
echo "🔍 Finding previous tag..."
PREV_TAG=$(git tag -l "framework/v*" | sort -V | tail -1)
if [[ "$PREV_TAG" == "$TAG_NAME" ]]; then
  PREV_TAG=$(git tag -l "framework/v*" | sort -V | tail -2 | head -1)
fi
echo "🔍 Previous tag: $PREV_TAG"

# Get message of the tag
echo "🔍 Getting previous tag message..."
PREV_CHANGELOG=$(git tag -l --format='%(contents)' "$PREV_TAG")
echo "📝 Previous changelog body: $PREV_CHANGELOG"

# Checking if tag message is the same as the changelog
if [[ "$PREV_CHANGELOG" == "$CHANGELOG_BODY" ]]; then
  echo "❌ Changelog is the same as the previous changelog"
  exit 1
fi

# Create and push tag
echo "🏷️ Creating tag: $TAG_NAME"
# Tags HEAD, the module's release commit; a rerun finds an existing tag on it and
# goes on, and a tag on another commit fails the job (release-tag.sh).
"$(dirname "$0")/release-tag.sh" "$TAG_NAME" "Release framework $VERSION" "$CHANGELOG_BODY"

# Create GitHub release
TITLE="Framework $VERSION"

# Mark prereleases when version contains a hyphen
PRERELEASE_FLAG=""
if [[ "$VERSION" == *-* ]]; then
  PRERELEASE_FLAG="--prerelease"
fi

LATEST_FLAG=""
if [[ "$VERSION" != *-* ]]; then
  LATEST_FLAG="--latest"
fi

BODY="## Framework Release $VERSION

$CHANGELOG_BODY

### Installation

\`\`\`bash
go get github.com/maximhq/bifrost/framework@$VERSION
\`\`\`

---
_This release was automatically created and uses core version: \`$CORE_VERSION\`_"

echo "🎉 Creating GitHub release for $TITLE..."
if gh release view "$TAG_NAME" >/dev/null 2>&1; then
  echo "ℹ️ Release $TAG_NAME already exists. Skipping creation."
else
  gh release create "$TAG_NAME" \
    --title "$TITLE" \
    --notes "$BODY" \
    ${PRERELEASE_FLAG} ${LATEST_FLAG}

fi

echo "✅ Framework released successfully"
echo "success=true" >> "$GITHUB_OUTPUT"
