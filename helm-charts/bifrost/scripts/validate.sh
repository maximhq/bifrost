#!/bin/bash
# Bifrost Helm Chart Validation Script
# This script validates the Helm chart before installation

set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

print_info() {
    echo -e "${BLUE}ℹ ${NC}$1"
}

print_success() {
    echo -e "${GREEN}✓ ${NC}$1"
}

print_error() {
    echo -e "${RED}✗ ${NC}$1"
}

print_banner() {
    echo ""
    echo -e "${BLUE}╔═══════════════════════════════════════════╗${NC}"
    echo -e "${BLUE}║                                           ║${NC}"
    echo -e "${BLUE}║      Bifrost Chart Validator             ║${NC}"
    echo -e "${BLUE}║                                           ║${NC}"
    echo -e "${BLUE}╚═══════════════════════════════════════════╝${NC}"
    echo ""
}

# Set explicit chart directory (parent of scripts directory)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART_DIR="$SCRIPT_DIR/.."

# Helm merges values files in order, so an example can override this validation-only tag.
VALIDATION_VALUES='image: {tag: v1.0.0}'

print_banner

# Check if Helm is installed
print_info "Checking Helm installation..."
if ! command -v helm &> /dev/null; then
    print_error "Helm is not installed"
    exit 1
fi
print_success "Helm is installed"

# Lint the chart
print_info "Linting Helm chart..."
if helm lint "$CHART_DIR" -f - <<<"$VALIDATION_VALUES"; then
    print_success "Chart linting passed"
else
    print_error "Chart linting failed"
    exit 1
fi

# Template the chart with default values
print_info "Templating chart with default values..."
if helm template test-release "$CHART_DIR" -f - <<<"$VALIDATION_VALUES" > /dev/null; then
    print_success "Default values template successful"
else
    print_error "Default values template failed"
    exit 1
fi

# Test all example configurations
print_info "Testing example configurations..."
for config in "$CHART_DIR"/values-examples/*.yaml; do
    config_name=$(basename "$config")
    print_info "  Testing $config_name..."
    if helm template test-release "$CHART_DIR" -f - -f "$config" <<<"$VALIDATION_VALUES" > /dev/null; then
        print_success "  $config_name: OK"
    else
        print_error "  $config_name: FAILED"
        exit 1
    fi
done

# Helm 3 contacts the cluster even with helm install --dry-run=client.
HELM_VERSION=$(helm version --template '{{.Version}}')
if [[ "$HELM_VERSION" == v3.* ]]; then
    print_info "Using the local template render for the Helm 3 installation check."
elif helm install test-release "$CHART_DIR" --dry-run=client -f - <<<"$VALIDATION_VALUES" > /dev/null; then
    print_success "Dry-run installation successful"
else
    print_error "Dry-run installation failed"
    exit 1
fi

echo ""
print_success "All validation checks passed!"
echo ""
print_info "Chart is ready for installation"

