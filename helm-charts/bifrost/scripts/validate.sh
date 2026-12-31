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

print_banner

# Check if Helm is installed
print_info "Checking Helm installation..."
if ! command -v helm &> /dev/null; then
    print_error "Helm is not installed"
    exit 1
fi
print_success "Helm is installed"

# The chart refuses to render without an image tag, so validation passes a placeholder
# tag, matching .github/workflows/scripts/validate-helm-templates.sh.
IMAGE_TAG_ARGS=(--set image.tag=v1.0.0)

# Lint the chart
print_info "Linting Helm chart..."
if helm lint "$CHART_DIR" "${IMAGE_TAG_ARGS[@]}"; then
    print_success "Chart linting passed"
else
    print_error "Chart linting failed"
    exit 1
fi

# Template the chart with default values
print_info "Templating chart with default values..."
if helm template test-release "$CHART_DIR" "${IMAGE_TAG_ARGS[@]}" > /dev/null; then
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
    # Keep a tag the example supplies itself, otherwise fill in the placeholder
    # one. Only helm's own `image.tag is required` error means the tag is
    # missing; any other error is a real defect in the example, so it is printed
    # and fails instead of being replaced by the placeholder on the second run.
    example_tag_args=("${IMAGE_TAG_ARGS[@]}")
    if render_output=$(helm template test-release "$CHART_DIR" -f "$config" 2>&1); then
        example_tag_args=()
    elif [[ "$render_output" != *"image.tag is required"* ]]; then
        print_error "  $config_name: FAILED"
        printf '%s\n' "$render_output"
        exit 1
    fi
    if render_output=$(helm template test-release "$CHART_DIR" -f "$config" "${example_tag_args[@]}" 2>&1); then
        print_success "  $config_name: OK"
    else
        print_error "  $config_name: FAILED"
        printf '%s\n' "$render_output"
        exit 1
    fi
done

# Dry run install, which contacts the API server by design. Without a reachable
# cluster it is skipped with a warning, so the chart checks above decide the exit
# code and the reason for a failure is printed instead of swallowed. `get --raw
# /version` needs no RBAC, unlike a service list, and the request carries a
# timeout so a stalled endpoint cannot block validation forever. Credential and
# permission errors fail instead of being reported as an offline cluster.
print_info "Performing dry-run installation..."
if ! command -v kubectl &> /dev/null; then
    print_info "Skipping dry-run installation: kubectl is not installed"
elif ! probe_error=$(kubectl --request-timeout=10s get --raw /version 2>&1); then
    if [[ "$probe_error" == *Unauthorized* || "$probe_error" == *"must be logged in"* || "$probe_error" == *Forbidden* || "$probe_error" == *"getting credentials"* ]]; then
        print_error "Dry-run installation failed: the cluster rejected the credentials"
        printf '%s\n' "$probe_error"
        exit 1
    fi
    print_info "Skipping dry-run installation: no reachable Kubernetes cluster"
elif ! dry_run_output=$(helm install test-release "$CHART_DIR" --dry-run --debug "${IMAGE_TAG_ARGS[@]}" 2>&1); then
    print_error "Dry-run installation failed"
    printf '%s\n' "$dry_run_output"
    exit 1
else
    print_success "Dry-run installation successful"
fi

echo ""
print_success "All validation checks passed!"
echo ""
print_info "Chart is ready for installation"
