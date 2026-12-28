#!/usr/bin/env bash
set -euo pipefail

# Release core component
# Usage: ./release-core.sh <version>

if [[ "${1:-}" == "" ]]; then
  echo "Usage: $0 <version>"
  echo "Example: $0 1.2.0"
  exit 1
fi
VERSION="$1"

TAG_NAME="core/v${VERSION}"

# The workflow checked out the commit this release starts from. Core adds no
# commit; the branch is checked to still be at that commit, and the tag goes on it.
: "${RELEASE_START_SHA:?RELEASE_START_SHA is required (the commit this release starts from)}"
RELEASE_BRANCH="${GITHUB_REF_NAME:-main}"
if [[ "$(git rev-parse HEAD)" != "$RELEASE_START_SHA" ]]; then
  echo "❌ HEAD is not the release start commit $RELEASE_START_SHA"
  exit 1
fi

echo "🔧 Releasing core v$VERSION..."

# Validate core build
echo "🔨 Validating core build..."
cd core

if [[ ! -f version ]]; then
  echo "❌ Missing core/version file"
  exit 1
fi
FILE_VERSION="$(cat version | tr -d '[:space:]')"
if [[ "$FILE_VERSION" != "$VERSION" ]]; then
  echo "❌ Version mismatch: arg=$VERSION, core/version=$FILE_VERSION"
  exit 1
fi

cd ..

# Capturing changelog
CHANGELOG_BODY=$(cat core/changelog.md)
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
PREV_TAG=$(git tag -l "core/v*" | sort -V | tail -1)
if [[ "$PREV_TAG" == "$TAG_NAME" ]]; then
  PREV_TAG=$(git tag -l "core/v*" | sort -V | tail -2 | head -1)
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

# Publishes nothing new; fails when the branch moved after the start commit and
# writes sha= for the next writer.
"$(dirname "$0")/release-push-commit.sh" "$RELEASE_START_SHA" "$RELEASE_BRANCH" >/dev/null

# Create and push tag
echo "🏷️ Creating tag: $TAG_NAME"
# Tags HEAD, the module's release commit; a rerun finds an existing tag on it and
# goes on, and a tag on another commit fails the job (release-tag.sh).
"$(dirname "$0")/release-tag.sh" "$TAG_NAME" "Release core v$VERSION" "$CHANGELOG_BODY"

# Create GitHub release
TITLE="Core v$VERSION"

# Mark prereleases when version contains a hyphen
PRERELEASE_FLAG=""
if [[ "$VERSION" == *-* ]]; then
  PRERELEASE_FLAG="--prerelease"
fi

LATEST_FLAG=""
if [[ "$VERSION" != *-* ]]; then
  LATEST_FLAG="--latest"
fi

BODY="## Core Release v$VERSION

$CHANGELOG_BODY

### Installation

\`\`\`bash
go get github.com/maximhq/bifrost/core@v$VERSION
\`\`\`

---
_This release was automatically created from version file: \`core/version\`_"

echo "🎉 Creating GitHub release for $TITLE..."
if gh release view "$TAG_NAME" >/dev/null 2>&1; then
  echo "ℹ️ Release $TAG_NAME already exists. Skipping creation."
else
  gh release create "$TAG_NAME" \
    --title "$TITLE" \
    --notes "$BODY" \
    ${PRERELEASE_FLAG} ${LATEST_FLAG}
fi

echo "✅ Core released successfully"
echo "success=true" >> "$GITHUB_OUTPUT"
