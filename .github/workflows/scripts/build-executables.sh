#!/usr/bin/env bash
set -euo pipefail

# Cross-compile Go binaries for multiple platforms
# Usage: ./build-executables.sh <version> [platforms]
# Examples:
#   ./build-executables.sh 1.4.15                                          # Build all platforms
#   ./build-executables.sh 1.4.15 "darwin/amd64 darwin/arm64 linux/amd64 windows/amd64"  # Build specific platforms
#   ./build-executables.sh 1.4.15 "linux/arm64"                            # Build single platform (native on ARM)

# Require version argument (matches usage)
if [[ -z "${1:-}" ]]; then
  echo "Usage: $0 <version> [platforms]" >&2
  exit 1
fi
VERSION="$1"
PLATFORM_FILTER="${2:-}"

echo "🔨 Building Go executables with version: $VERSION"

# Get the script directory and project root
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"

# Clean and create dist directory
rm -rf "$PROJECT_ROOT/dist"
mkdir -p "$PROJECT_ROOT/dist"

# Define platforms — use filter if provided, otherwise build all
all_platforms=(
  "darwin/amd64"
  "darwin/arm64"
  "linux/amd64"
  "linux/arm64"
  "windows/amd64"
)

if [[ -n "$PLATFORM_FILTER" ]]; then
  platforms=()
  for p in $PLATFORM_FILTER; do
    platforms+=("$p")
  done
  echo "📋 Building filtered platforms: ${platforms[*]}"
else
  platforms=("${all_platforms[@]}")
  echo "📋 Building all platforms: ${platforms[*]}"
fi

# Detect host architecture for native build detection
HOST_ARCH=$(uname -m)

MODULE_PATH="$PROJECT_ROOT/transports/bifrost-http"

# License inventory of the UI packages, the same for every platform. It reads ui/node_modules,
# which the UI build that runs before this script has installed.
LICENSES_WORK="$(mktemp -d)"
trap 'rm -rf "$LICENSES_WORK"' EXIT
node "$PROJECT_ROOT/ui/scripts/thirdPartyLicenses.mjs" "$LICENSES_WORK/ui.txt"


for platform in "${platforms[@]}"; do
  IFS='/' read -r PLATFORM_DIR GOARCH <<< "$platform"

  case "$PLATFORM_DIR" in
    "windows") GOOS="windows" ;;
    "darwin")  GOOS="darwin" ;;
    "linux")   GOOS="linux" ;;
    *) echo "Unsupported platform: $PLATFORM_DIR"; exit 1 ;;
  esac

  output_name="bifrost-http"
  [[ "$GOOS" = "windows" ]] && output_name+='.exe'

  # Build tags of this platform's binary; the license inventory below reads the same set.
  BUILD_TAGS=""
  [[ "$GOOS" = "linux" ]] && BUILD_TAGS="netgo,osusergo,sqlite_static"
  # The Linux binaries are linked statically with the GNU toolchain, so they contain glibc.
  STATIC_LIBC=""
  [[ "$GOOS" = "linux" ]] && STATIC_LIBC="glibc"

  echo "Building bifrost-http for $PLATFORM_DIR/$GOARCH..."
  mkdir -p "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH"

  # Change to the module directory for building
  cd "$MODULE_PATH"

  if [[ "$GOOS" = "linux" ]]; then
    # Detect native build: if target arch matches host, use system compiler
    if [[ "$GOARCH" = "arm64" ]] && [[ "$HOST_ARCH" = "aarch64" || "$HOST_ARCH" = "arm64" ]]; then
      echo "  🏠 Native ARM64 build detected — using system compiler"
      CC_COMPILER="${CC:-gcc}"
      CXX_COMPILER="${CXX:-g++}"
    elif [[ "$GOARCH" = "amd64" ]] && [[ "$HOST_ARCH" = "x86_64" ]]; then
      echo "  🏠 Native AMD64 build detected — using system compiler"
      CC_COMPILER="${CC:-gcc}"
      CXX_COMPILER="${CXX:-g++}"
    elif [[ "$GOARCH" = "amd64" ]]; then
      CC_COMPILER="x86_64-linux-musl-gcc"
      CXX_COMPILER="x86_64-linux-musl-g++"
    elif [[ "$GOARCH" = "arm64" ]]; then
      CC_COMPILER="aarch64-linux-musl-gcc"
      CXX_COMPILER="aarch64-linux-musl-g++"
    fi

    BUILD_ENV=(
      GOWORK=off
      CGO_ENABLED=1
      GOOS="$GOOS"
      GOARCH="$GOARCH"
      CC="$CC_COMPILER"
      CXX="$CXX_COMPILER"
    )
    if [[ "$GOARCH" = "amd64" ]]; then
      # Pin the x86-64-v1 ISA baseline so GCC on newer builders does not emit
      # BMI2/AVX/etc. instructions into statically linked cgo objects (#11816).
      BASE_CGO_CFLAGS="$(GOWORK=off GOOS="$GOOS" GOARCH="$GOARCH" go env CGO_CFLAGS)"
      BASE_CGO_CXXFLAGS="$(GOWORK=off GOOS="$GOOS" GOARCH="$GOARCH" go env CGO_CXXFLAGS)"
      BUILD_ENV+=(
        GOAMD64=v1
        "CGO_CFLAGS=${BASE_CGO_CFLAGS:+${BASE_CGO_CFLAGS} }-march=x86-64 -mtune=generic -mno-sse3 -mno-ssse3 -mno-sse4.1 -mno-sse4.2 -mno-popcnt -mno-avx -mno-avx2 -mno-bmi -mno-bmi2 -mno-fma -mno-f16c -mno-lzcnt -mno-movbe -mno-sha -mno-gfni -mno-aes -mno-pclmul -mno-adx -mno-rdrnd"
        "CGO_CXXFLAGS=${BASE_CGO_CXXFLAGS:+${BASE_CGO_CXXFLAGS} }-march=x86-64 -mtune=generic -mno-sse3 -mno-ssse3 -mno-sse4.1 -mno-sse4.2 -mno-popcnt -mno-avx -mno-avx2 -mno-bmi -mno-bmi2 -mno-fma -mno-f16c -mno-lzcnt -mno-movbe -mno-sha -mno-gfni -mno-aes -mno-pclmul -mno-adx -mno-rdrnd"
      )
    fi

    env "${BUILD_ENV[@]}" \
      go build -trimpath -tags "$BUILD_TAGS" \
      -ldflags "-s -w -buildid= -extldflags '-static' -X main.Version=v${VERSION}" \
      -o "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH/$output_name" .

  elif [[ "$GOOS" = "windows" ]]; then
    if [[ "$GOARCH" = "amd64" ]]; then
      CC_COMPILER="x86_64-w64-mingw32-gcc"
      CXX_COMPILER="x86_64-w64-mingw32-g++"
    fi

    env GOWORK=off CGO_ENABLED=1 GOOS="$GOOS" GOARCH="$GOARCH" CC="$CC_COMPILER" CXX="$CXX_COMPILER" \
      go build -trimpath -ldflags "-s -w -buildid= -X main.Version=v${VERSION}" \
      -o "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH/$output_name" .

   else # Darwin (macOS)
    if [[ "$GOARCH" = "amd64" ]]; then
      CC_COMPILER="o64-clang"
      CXX_COMPILER="o64-clang++"
    elif [[ "$GOARCH" = "arm64" ]]; then
      CC_COMPILER="oa64-clang"
      CXX_COMPILER="oa64-clang++"
    fi

    env GOWORK=off CGO_ENABLED=1 GOOS="$GOOS" GOARCH="$GOARCH" CC="$CC_COMPILER" CXX="$CXX_COMPILER" \
      go build -trimpath -ldflags "-s -w -buildid= -X main.Version=v${VERSION}" \
      -o "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH/$output_name" .
  fi

  # Generate SHA-256 checksum for the binary
  (cd "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH" && shasum -a 256 "$output_name" > "$output_name.sha256")
  echo "  → checksum: $(cat "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH/$output_name.sha256")"

  # License inventory for this platform's module set, uploaded beside the binary
  env GOWORK=off CGO_ENABLED=1 GOOS="$GOOS" GOARCH="$GOARCH" LICENSE_BUILD_TAGS="$BUILD_TAGS" LICENSE_STATIC_LIBC="$STATIC_LIBC" \
    sh "$PROJECT_ROOT/transports/third-party-licenses.sh" "$MODULE_PATH" \
    "$PROJECT_ROOT/dist/$PLATFORM_DIR/$GOARCH/THIRD_PARTY_LICENSES.txt" "$LICENSES_WORK/ui.txt"

  # Change back to project root
  cd "$PROJECT_ROOT"
done

echo "✅ All binaries built successfully"
