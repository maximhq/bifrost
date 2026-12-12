#!/usr/bin/env bash
set -euo pipefail

# Helm template validation script for Bifrost
# Validates all storage and vector store combinations render correctly

echo "🔍 Validating Helm Chart Templates..."
echo "======================================"

# Color codes for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
NC='\033[0m' # No Color

# Track test results
TESTS_PASSED=0
TESTS_FAILED=0

# Function to report test result
report_result() {
  local test_name=$1
  local result=$2
  
  if [ "$result" -eq 0 ]; then
    echo -e "${GREEN}✅ $test_name${NC}"
    TESTS_PASSED=$((TESTS_PASSED + 1))
  else
    echo -e "${RED}❌ $test_name${NC}"
    TESTS_FAILED=$((TESTS_FAILED + 1))
  fi
}

# Function to test a helm template combination
test_template() {
  local test_name=$1
  shift
  local helm_args=("$@")
  
  if helm template bifrost ./helm-charts/bifrost \
    --set image.tag=v1.0.0 \
    "${helm_args[@]}" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 0
    return 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  Error output:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
    return 1
  fi
}

# 1. Storage Combinations (9 tests)
echo ""
echo -e "${CYAN}📦 1/10 - Testing Storage Combinations (9 tests)...${NC}"
echo "---------------------------------------------------"

# config=no, logs=no
test_template "config=no, logs=no" \
  --set storage.configStore.enabled=false \
  --set storage.logsStore.enabled=false \
  --set postgresql.enabled=false

# config=no, logs=sqlite
test_template "config=no, logs=sqlite" \
  --set storage.configStore.enabled=false \
  --set storage.logsStore.enabled=true \
  --set storage.mode=sqlite \
  --set postgresql.enabled=false

# config=no, logs=postgres
test_template "config=no, logs=postgres" \
  --set storage.configStore.enabled=false \
  --set storage.logsStore.enabled=true \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

# config=sqlite, logs=no
test_template "config=sqlite, logs=no" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=false \
  --set storage.mode=sqlite \
  --set postgresql.enabled=false

# config=sqlite, logs=sqlite
test_template "config=sqlite, logs=sqlite" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=true \
  --set storage.mode=sqlite \
  --set postgresql.enabled=false

# config=sqlite, logs=postgres
test_template "config=sqlite, logs=postgres" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=true \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

# config=postgres, logs=no
test_template "config=postgres, logs=no" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=false \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

# config=postgres, logs=sqlite
test_template "config=postgres, logs=sqlite" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=true \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

# config=postgres, logs=postgres
test_template "config=postgres, logs=postgres" \
  --set storage.configStore.enabled=true \
  --set storage.logsStore.enabled=true \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

# 2. Vector Store Combinations (6 tests)
echo ""
echo -e "${CYAN}🗄️  2/10 - Testing Vector Store Combinations (6 tests)...${NC}"
echo "--------------------------------------------------------"

# Weaviate
test_template "vectorStore=weaviate" \
  --set vectorStore.enabled=true \
  --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.enabled=true

# Redis
test_template "vectorStore=redis" \
  --set vectorStore.enabled=true \
  --set vectorStore.type=redis \
  --set vectorStore.redis.enabled=true

# Qdrant
test_template "vectorStore=qdrant" \
  --set vectorStore.enabled=true \
  --set vectorStore.type=qdrant \
  --set vectorStore.qdrant.enabled=true

# postgres + weaviate
test_template "postgres + weaviate" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  --set vectorStore.enabled=true \
  --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.enabled=true

# postgres + qdrant
test_template "postgres + qdrant" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  --set vectorStore.enabled=true \
  --set vectorStore.type=qdrant \
  --set vectorStore.qdrant.enabled=true

# sqlite + qdrant
test_template "sqlite + qdrant" \
  --set storage.mode=sqlite \
  --set postgresql.enabled=false \
  --set vectorStore.enabled=true \
  --set vectorStore.type=qdrant \
  --set vectorStore.qdrant.enabled=true

# 3. Special Configurations (7 tests)
echo ""
echo -e "${CYAN}⚙️  3/10 - Testing Special Configurations (7 tests)...${NC}"
echo "-----------------------------------------------------"

# semantic cache: direct mode (dimension: 1, no provider/keys)
test_template "semanticCache: direct mode (dimension: 1)" \
  --set bifrost.plugins.semanticCache.enabled=true \
  --set bifrost.plugins.semanticCache.config.dimension=1 \
  --set bifrost.plugins.semanticCache.config.ttl=30m \
  --set vectorStore.enabled=true \
  --set vectorStore.type=redis \
  --set vectorStore.redis.enabled=true

# semantic cache: semantic mode (dimension > 1, requires provider/keys)
test_template "semanticCache: semantic mode (dimension: 1536)" \
  --set bifrost.plugins.semanticCache.enabled=true \
  --set bifrost.plugins.semanticCache.config.dimension=1536 \
  --set bifrost.plugins.semanticCache.config.provider=openai \
  --set 'bifrost.plugins.semanticCache.config.keys[0]=sk-test' \
  --set vectorStore.enabled=true \
  --set vectorStore.type=redis \
  --set vectorStore.redis.enabled=true

# semantic cache: direct mode with redis + postgres
test_template "semanticCache: direct mode + postgres" \
  --set bifrost.plugins.semanticCache.enabled=true \
  --set bifrost.plugins.semanticCache.config.dimension=1 \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  --set vectorStore.enabled=true \
  --set vectorStore.type=redis \
  --set vectorStore.redis.enabled=true

# sqlite + persistence + autoscaling (StatefulSet HPA)
test_template "sqlite + persistence + autoscaling (StatefulSet)" \
  --set storage.mode=sqlite \
  --set storage.persistence.enabled=true \
  --set postgresql.enabled=false \
  --set autoscaling.enabled=true \
  --set autoscaling.minReplicas=2 \
  --set autoscaling.maxReplicas=5

# postgres + autoscaling (Deployment HPA)
test_template "postgres + autoscaling (Deployment)" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  --set autoscaling.enabled=true \
  --set autoscaling.minReplicas=2 \
  --set autoscaling.maxReplicas=5

# ingress enabled
test_template "ingress enabled" \
  --set ingress.enabled=true \
  --set ingress.className=nginx \
  --set 'ingress.hosts[0].host=bifrost.example.com' \
  --set 'ingress.hosts[0].paths[0].path=/' \
  --set 'ingress.hosts[0].paths[0].pathType=Prefix'

# full production-like config
test_template "production-like config" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  --set vectorStore.enabled=true \
  --set vectorStore.type=qdrant \
  --set vectorStore.qdrant.enabled=true \
  --set autoscaling.enabled=true \
  --set ingress.enabled=true \
  --set ingress.className=nginx \
  --set 'ingress.hosts[0].host=bifrost.example.com' \
  --set 'ingress.hosts[0].paths[0].path=/' \
  --set 'ingress.hosts[0].paths[0].pathType=Prefix'

# 4. New Property Rendering (Gap 1-8 tests)
echo ""
echo -e "${CYAN}🆕 4/10 - Testing New Property Rendering (Gap 1-8)...${NC}"
echo "-----------------------------------------------------"

# Gap 1+2: Client new properties
test_template "client: new properties (Gap 1+2)" \
  --set bifrost.client.asyncJobResultTTL=300 \
  --set 'bifrost.client.requiredHeaders[0]=X-Request-ID' \
  --set 'bifrost.client.loggingHeaders[0]=X-Trace-ID' \
  --set 'bifrost.client.allowedHeaders[0]=Authorization' \
  --set bifrost.client.mcpAgentDepth=5 \
  --set bifrost.client.mcpToolExecutionTimeout=30 \
  --set bifrost.client.mcpCodeModeBindingLevel=server \
  --set bifrost.client.mcpToolSyncInterval=60 \
  --set bifrost.client.hideDeletedVirtualKeysInFilters=true

# Gap 3: OTel plugin with new fields
test_template "otel: headers + tls_ca_cert + insecure (Gap 3)" \
  --set bifrost.plugins.otel.enabled=true \
  --set bifrost.plugins.otel.config.collector_url=otel:4317 \
  --set bifrost.plugins.otel.config.trace_type=genai_extension \
  --set bifrost.plugins.otel.config.protocol=grpc \
  --set 'bifrost.plugins.otel.config.headers.Authorization=Bearer token' \
  --set bifrost.plugins.otel.config.tls_ca_cert=/certs/ca.pem \
  --set bifrost.plugins.otel.config.insecure=true

# Gap 4: Governance plugin with new fields
test_template "governance: required_headers + is_enterprise (Gap 4)" \
  --set bifrost.plugins.governance.enabled=true \
  --set 'bifrost.plugins.governance.config.required_headers[0]=X-Team-ID' \
  --set bifrost.plugins.governance.config.is_enterprise=true

# Gap 5: Governance modelConfigs + providers
test_template "governance: modelConfigs + providers (Gap 5)" \
  --set 'bifrost.governance.modelConfigs[0].id=mc-1' \
  --set 'bifrost.governance.modelConfigs[0].model_name=gpt-4o' \
  --set 'bifrost.governance.providers[0].name=openai'

# Gap 6: MCP new fields
test_template "mcp: toolSyncInterval + codeModeBindingLevel (Gap 6)" \
  --set bifrost.mcp.enabled=true \
  --set bifrost.mcp.toolSyncInterval=10m \
  --set bifrost.mcp.toolManagerConfig.codeModeBindingLevel=server \
  --set 'bifrost.mcp.clientConfigs[0].name=test' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=http://localhost:3000' \
  --set 'bifrost.mcp.clientConfigs[0].clientId=client-1' \
  --set 'bifrost.mcp.clientConfigs[0].isCodeModeClient=true' \
  --set 'bifrost.mcp.clientConfigs[0].toolSyncInterval=5m'

test_template "mcp: maxProtocolVersion global + per-client" \
  --set bifrost.mcp.enabled=true \
  --set bifrost.mcp.maxProtocolVersion=auto \
  --set 'bifrost.mcp.clientConfigs[0].name=test' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=http://localhost:3000' \
  --set 'bifrost.mcp.clientConfigs[0].maxProtocolVersion=2025-06-18'

test_template "mcp: per-client serverTypeOnSlug" \
  --set bifrost.mcp.enabled=true \
  --set 'bifrost.mcp.clientConfigs[0].name=test' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=http://localhost:3000' \
  --set 'bifrost.mcp.clientConfigs[0].isCodeModeClient=true' \
  --set 'bifrost.mcp.clientConfigs[0].serverTypeOnSlug=disabled'

# Gap 7: Cluster with region
test_template "cluster: region (Gap 7)" \
  --set bifrost.cluster.enabled=true \
  --set 'bifrost.cluster.peers[0]=peer-0:7946' \
  --set bifrost.cluster.gossip.port=7946 \
  --set bifrost.cluster.gossip.config.timeoutSeconds=10 \
  --set bifrost.cluster.gossip.config.successThreshold=3 \
  --set bifrost.cluster.gossip.config.failureThreshold=3 \
  --set bifrost.cluster.region=us-east-1

# Gap 9: Server config
test_template "server: readBufferSize (Gap 9)" \
  --set bifrost.server.readBufferSize=131072

# Gap 8: Combined production-like with all new fields
test_template "combined: all new Gap 1-9 fields" \
  --set bifrost.client.asyncJobResultTTL=300 \
  --set bifrost.client.mcpAgentDepth=5 \
  --set bifrost.client.hideDeletedVirtualKeysInFilters=true \
  --set bifrost.plugins.otel.enabled=true \
  --set bifrost.plugins.otel.config.collector_url=otel:4317 \
  --set bifrost.plugins.otel.config.trace_type=genai_extension \
  --set bifrost.plugins.otel.config.protocol=grpc \
  --set bifrost.plugins.otel.config.insecure=true \
  --set bifrost.plugins.governance.enabled=true \
  --set bifrost.plugins.governance.config.is_enterprise=true \
  --set bifrost.cluster.enabled=true \
  --set 'bifrost.cluster.peers[0]=peer-0:7946' \
  --set bifrost.cluster.gossip.port=7946 \
  --set bifrost.cluster.gossip.config.timeoutSeconds=10 \
  --set bifrost.cluster.gossip.config.successThreshold=3 \
  --set bifrost.cluster.gossip.config.failureThreshold=3 \
  --set bifrost.cluster.region=us-west-2 \
  --set bifrost.server.readBufferSize=131072

# 5. Plugin Name Validation
echo ""
echo -e "${CYAN}🔌 5/10 - Validating Plugin Names Match Go Registry...${NC}"
echo "------------------------------------------------------"

# Verify semantic cache plugin renders with correct name ("semantic_cache", not "semantic_cache")
# Go registry: plugins/semantic_cache/main.go defines PluginName = "semantic_cache"
test_name="semanticCache plugin name matches Go registry (semantic_cache)"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  --set bifrost.plugins.semanticCache.enabled=true \
  --set bifrost.plugins.semanticCache.config.dimension=1536 \
  --set bifrost.plugins.semanticCache.config.provider=openai \
  --set 'bifrost.plugins.semanticCache.config.keys[0]=sk-test' \
  --set vectorStore.enabled=true \
  --set vectorStore.type=redis \
  --set vectorStore.redis.enabled=true \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '"name"[[:space:]]*:[[:space:]]*"semantic_cache"' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# 6. Custom Plugin Placement and Order Rendering
echo ""
echo -e "${CYAN}🔧 6/10 - Validating Custom Plugin placement and order Rendering...${NC}"
echo "-------------------------------------------------------------------"

# Test custom plugin renders successfully with placement and order
test_template "custom plugin with placement and order" \
  --set 'bifrost.plugins.custom[0].name=my-plugin' \
  --set 'bifrost.plugins.custom[0].enabled=true' \
  --set 'bifrost.plugins.custom[0].path=/plugins/my-plugin.so' \
  --set 'bifrost.plugins.custom[0].placement=pre_builtin' \
  --set 'bifrost.plugins.custom[0].order=2'

# Verify placement appears in rendered output
test_name="custom plugin rendered JSON contains placement field"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  --set 'bifrost.plugins.custom[0].name=my-plugin' \
  --set 'bifrost.plugins.custom[0].enabled=true' \
  --set 'bifrost.plugins.custom[0].path=/plugins/my-plugin.so' \
  --set 'bifrost.plugins.custom[0].placement=pre_builtin' \
  --set 'bifrost.plugins.custom[0].order=2' \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '"placement"[[:space:]]*:[[:space:]]*"pre_builtin"' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  placement field not found in rendered output${NC}"
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# Verify order appears in rendered output
test_name="custom plugin rendered JSON contains order field"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  --set 'bifrost.plugins.custom[0].name=my-plugin' \
  --set 'bifrost.plugins.custom[0].enabled=true' \
  --set 'bifrost.plugins.custom[0].path=/plugins/my-plugin.so' \
  --set 'bifrost.plugins.custom[0].placement=pre_builtin' \
  --set 'bifrost.plugins.custom[0].order=2' \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '"order"[[:space:]]*:[[:space:]]*2' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  order field not found in rendered output${NC}"
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# 7. Security Context Rendering
echo ""
echo -e "${CYAN}🔒 7/10 - Validating OpenShift-compatible Security Contexts...${NC}"
echo "----------------------------------------------------------------"

# Images before v1.6.4 use a non-numeric `USER appuser`, so kubelet can only
# verify runAsNonRoot when the chart pins runAsUser. The default render must
# carry runAsUser: 1000; OpenShift users unset it with explicit nulls (tested
# below).
test_name="default Bifrost pod sets runAsUser: 1000 (kubelet runAsNonRoot verification)"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  -s templates/stateful.yaml \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '^[[:space:]]*runAsUser:[[:space:]]*1000$' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  runAsUser: 1000 missing from default render (pre-v1.6.4 images have non-numeric USER, so runAsNonRoot fails without it)${NC}"
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# Postgres mode renders a Deployment (not the sqlite StatefulSet); assert the
# UID pin holds on that code path too.
test_name="postgres-mode Bifrost pod sets runAsUser: 1000 (kubelet runAsNonRoot verification)"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass \
  -s templates/deployment.yaml \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '^[[:space:]]*runAsUser:[[:space:]]*1000$' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  runAsUser: 1000 missing from postgres render (pre-v1.6.4 images have non-numeric USER, so runAsNonRoot fails without it)${NC}"
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# OpenShift path: explicit nulls must unset the UID pins so the SCC can
# assign an arbitrary UID.
test_name="OpenShift override (runAsUser/fsGroup null) removes UID pins"
if helm template bifrost ./helm-charts/bifrost \
  --set image.tag=v1.0.0 \
  --set podSecurityContext.runAsUser=null \
  --set podSecurityContext.fsGroup=null \
  --set securityContext.runAsUser=null \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -Eq '^[[:space:]]*(runAsUser|fsGroup):' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  runAsUser/fsGroup still rendered with null overrides (OpenShift SCC cannot assign a UID)${NC}"
  else
    report_result "$test_name" 0
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

# 8. Pod Scheduling: topologySpreadConstraints
echo ""
echo -e "${CYAN}🗺️  8/10 - Validating topologySpreadConstraints Rendering...${NC}"
echo "----------------------------------------------------------------"

# Values files for the sections below live in a private directory (not fixed /tmp paths,
# which another user on a shared host could pre-create as symlinks).
VALUES_DIR=$(mktemp -d)
trap 'rm -rf "$VALUES_DIR"' EXIT

# check_workload renders the chart and runs a python assertion against the Bifrost
# server workload (Deployment or StatefulSet). The assertion sees `w` (the workload
# document); it prints nothing on success and a reason on failure.
check_workload() {
  local test_name=$1
  local assertion=$2
  shift 2
  if ! helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 "$@" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  Error output:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
    return
  fi
  local reason
  reason=$(ASSERTION="$assertion" python3 -c '
import os, yaml
docs = [d for d in yaml.safe_load_all(open("/tmp/helm-template-output.yaml")) if d]
ws = [d for d in docs if d.get("kind") in ("Deployment", "StatefulSet") and d["metadata"]["name"] == "bifrost"]
if len(ws) != 1:
    print("expected exactly one bifrost Deployment/StatefulSet, got %d" % len(ws))
else:
    w = ws[0]
    try:
        exec(os.environ["ASSERTION"])
    except AssertionError as e:
        print(e or "assertion failed")
    except Exception as e:
        print("%s: %s" % (type(e).__name__, e))
' 2>&1 || true)
  if [ -z "$reason" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  $reason${NC}"
  fi
}

# check_config renders the chart and runs a Python assertion against the rendered config.json,
# available to the assertion as `cfg`.
check_config() {
  local test_name=$1
  local assertion=$2
  shift 2
  if ! helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 "$@" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  Error output:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
    return
  fi
  local reason
  reason=$(ASSERTION="$assertion" python3 -c '
import json, os, yaml
docs = [d for d in yaml.safe_load_all(open("/tmp/helm-template-output.yaml")) if d]
cms = [d for d in docs if d.get("kind") == "ConfigMap" and "config.json" in (d.get("data") or {})]
if len(cms) != 1:
    print("expected exactly one ConfigMap carrying config.json, got %d" % len(cms))
else:
    cfg = json.loads(cms[0]["data"]["config.json"])
    try:
        exec(os.environ["ASSERTION"])
    except AssertionError as e:
        print(e or "assertion failed")
    except Exception as e:
        print("%s: %s" % (type(e).__name__, e))
' 2>&1 || true)
  if [ -z "$reason" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  $reason${NC}"
  fi
}

# expect_render_failure asserts the chart refuses the values (schema or template guard).
expect_render_failure() {
  local test_name=$1
  local expected=$2
  shift 2
  if helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 "$@" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  render succeeded; expected it to fail with: $expected${NC}"
  elif grep -q -- "$expected" /tmp/helm-template-output.yaml; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  render failed for another reason:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
  fi
}

cat > "$VALUES_DIR/tsc-values.yaml" << 'VALS'
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: ScheduleAnyway
  - maxSkew: 2
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: DoNotSchedule
    minDomains: 2
    matchLabelKeys: ["pod-template-hash"]
    nodeAffinityPolicy: Honor
    nodeTaintsPolicy: Ignore
    labelSelector:
      matchLabels:
        team: platform
VALS

check_workload "topologySpreadConstraints: omitted by default" \
  'assert "topologySpreadConstraints" not in w["spec"]["template"]["spec"], "rendered without being configured"'

check_workload "topologySpreadConstraints: Deployment fills labelSelector with the pod selector" \
  'tsc = w["spec"]["template"]["spec"]["topologySpreadConstraints"]
assert w["kind"] == "Deployment", "expected a Deployment in postgres mode, got %s" % w["kind"]
assert tsc[0]["labelSelector"] == {"matchLabels": w["spec"]["selector"]["matchLabels"]}, "default labelSelector %r does not match the workload selector %r" % (tsc[0]["labelSelector"], w["spec"]["selector"]["matchLabels"])
assert (tsc[0]["maxSkew"], tsc[0]["topologyKey"], tsc[0]["whenUnsatisfiable"]) == (1, "topology.kubernetes.io/zone", "ScheduleAnyway"), "constraint fields changed: %r" % tsc[0]' \
  -f "$VALUES_DIR/tsc-values.yaml" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

check_workload "topologySpreadConstraints: StatefulSet fills labelSelector with the pod selector" \
  'tsc = w["spec"]["template"]["spec"]["topologySpreadConstraints"]
assert w["kind"] == "StatefulSet", "expected a StatefulSet in sqlite+persistence mode, got %s" % w["kind"]
assert tsc[0]["labelSelector"] == {"matchLabels": w["spec"]["selector"]["matchLabels"]}, "default labelSelector %r does not match the workload selector %r" % (tsc[0]["labelSelector"], w["spec"]["selector"]["matchLabels"])' \
  -f "$VALUES_DIR/tsc-values.yaml"

check_workload "topologySpreadConstraints: explicit labelSelector and optional fields pass through" \
  'tsc = w["spec"]["template"]["spec"]["topologySpreadConstraints"]
assert len(tsc) == 2, "expected 2 constraints, got %d" % len(tsc)
assert tsc[1] == {"maxSkew": 2, "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "DoNotSchedule", "minDomains": 2, "matchLabelKeys": ["pod-template-hash"], "nodeAffinityPolicy": "Honor", "nodeTaintsPolicy": "Ignore", "labelSelector": {"matchLabels": {"team": "platform"}}}, "second constraint was altered: %r" % tsc[1]' \
  -f "$VALUES_DIR/tsc-values.yaml"

expect_render_failure "topologySpreadConstraints: schema rejects an unknown whenUnsatisfiable" \
  "whenUnsatisfiable" \
  --set 'topologySpreadConstraints[0].maxSkew=1' \
  --set 'topologySpreadConstraints[0].topologyKey=kubernetes.io/hostname' \
  --set 'topologySpreadConstraints[0].whenUnsatisfiable=Sometimes'

expect_render_failure "topologySpreadConstraints: schema requires topologyKey" \
  "topologyKey" \
  --set 'topologySpreadConstraints[0].maxSkew=1' \
  --set 'topologySpreadConstraints[0].whenUnsatisfiable=DoNotSchedule'

# Kubernetes rejects minDomains unless whenUnsatisfiable is DoNotSchedule.
expect_render_failure "topologySpreadConstraints: schema rejects minDomains with ScheduleAnyway" \
  "DoNotSchedule" \
  --set 'topologySpreadConstraints[0].maxSkew=1' \
  --set 'topologySpreadConstraints[0].topologyKey=topology.kubernetes.io/zone' \
  --set 'topologySpreadConstraints[0].whenUnsatisfiable=ScheduleAnyway' \
  --set 'topologySpreadConstraints[0].minDomains=2'

# An explicit empty selector matches every pod in the namespace; only an absent one is defaulted.
cat > "$VALUES_DIR/tsc-empty-selector.yaml" << 'VALS'
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector: {}
VALS
check_workload "topologySpreadConstraints: explicit empty labelSelector is kept" \
  'tsc = w["spec"]["template"]["spec"]["topologySpreadConstraints"]
assert tsc[0]["labelSelector"] == {}, "explicit {} selector was replaced with %r" % tsc[0]["labelSelector"]' \
  -f "$VALUES_DIR/tsc-empty-selector.yaml"
rm -f "$VALUES_DIR/tsc-empty-selector.yaml"

rm -f "$VALUES_DIR/tsc-values.yaml"

# 9. Sidecars: native (initContainers entry with restartPolicy: Always) and regular (extraContainers)
echo ""
echo -e "${CYAN}🛵 9/10 - Validating Sidecar Container Rendering...${NC}"
echo "----------------------------------------------------------------"

# Native sidecars need Kubernetes 1.29+, and Helm's default .Capabilities.KubeVersion varies by
# Helm release (v4.0.0, used in CI, reports v1.20.0), so every render of these values pins it.
cat > "$VALUES_DIR/sidecar-values.yaml" << 'VALS'
initContainers:
  - name: native-proxy
    image: busybox:1.36
    restartPolicy: Always
    command: ["sh", "-c", "sleep infinity"]
  - name: setup
    image: busybox:1.36
    command: ["true"]
extraContainers:
  - name: classic-shipper
    image: busybox:1.36
    command: ["sh", "-c", "sleep infinity"]
VALS

check_workload "sidecars: no extra or init containers by default" \
  's = w["spec"]["template"]["spec"]
assert "initContainers" not in s, "initContainers rendered without being configured: %r" % s.get("initContainers")
assert [c["name"] for c in s["containers"]] == ["bifrost"], "unexpected containers: %r" % [c["name"] for c in s["containers"]]'

check_workload "sidecars: Deployment keeps the native sidecar init container as given and appends extraContainers" \
  's = w["spec"]["template"]["spec"]
assert w["kind"] == "Deployment", "expected a Deployment in postgres mode, got %s" % w["kind"]
assert [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]] == [("native-proxy", "Always"), ("setup", None)], "init containers: %r" % [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]]
assert [c["name"] for c in s["containers"]] == ["bifrost", "classic-shipper"], "containers: %r" % [c["name"] for c in s["containers"]]
assert s["containers"][1]["command"] == ["sh", "-c", "sleep infinity"], "extraContainers entry was altered: %r" % s["containers"][1]' \
  --kube-version 1.29.0 \
  -f "$VALUES_DIR/sidecar-values.yaml" \
  --set storage.mode=postgres \
  --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass

check_workload "sidecars: StatefulSet keeps the native sidecar init container as given and appends extraContainers" \
  's = w["spec"]["template"]["spec"]
assert w["kind"] == "StatefulSet", "expected a StatefulSet in sqlite+persistence mode, got %s" % w["kind"]
assert [c["name"] for c in s["containers"]] == ["bifrost", "classic-shipper"], "containers: %r" % [c["name"] for c in s["containers"]]
assert s["containers"][1]["command"] == ["sh", "-c", "sleep infinity"], "extraContainers entry was altered: %r" % s["containers"][1]
assert [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]] == [("native-proxy", "Always"), ("setup", None)], "init containers: %r" % [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]]' \
  --kube-version 1.29.0 \
  -f "$VALUES_DIR/sidecar-values.yaml"

check_workload "sidecars: native sidecar renders on Kubernetes 1.29" \
  's = w["spec"]["template"]["spec"]
assert [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]] == [("native-proxy", "Always"), ("setup", None)], "init containers: %r" % [(c["name"], c.get("restartPolicy")) for c in s["initContainers"]]' \
  --kube-version 1.29.0 \
  -f "$VALUES_DIR/sidecar-values.yaml"

check_workload "sidecars: regular initContainers still render on Kubernetes 1.28" \
  's = w["spec"]["template"]["spec"]
assert [c["name"] for c in s["initContainers"]] == ["setup"], "init containers: %r" % [c["name"] for c in s["initContainers"]]' \
  --kube-version 1.28.0 \
  --set 'initContainers[0].name=setup' \
  --set 'initContainers[0].image=busybox:1.36'

expect_render_failure "sidecars: native sidecar refused on Kubernetes 1.28" \
  "needs Kubernetes 1.29 or newer" \
  --kube-version 1.28.0 \
  -f "$VALUES_DIR/sidecar-values.yaml"

expect_render_failure "sidecars: schema requires an image on extraContainers" \
  "image" \
  --set 'extraContainers[0].name=no-image'

rm -f "$VALUES_DIR/sidecar-values.yaml"

# Bundled PostgreSQL tuning and persistent volume metadata.
cat > "$VALUES_DIR/postgresql-tuning.yaml" << 'VALS'
storage:
  mode: postgres
postgresql:
  enabled: true
  primary:
    extraArgs: ["-c", "max_connections=200", "-c", "shared_buffers=256MB"]
    persistence:
      annotations:
        example.com/storage-profile: "fast"
VALS

check_workload "postgresql: tuning and volume metadata omitted by default" \
  'pg = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-postgresql")
pvc = next(d for d in docs if d.get("kind") == "PersistentVolumeClaim")
assert "args" not in pg["spec"]["template"]["spec"]["containers"][0], "PostgreSQL manifest contract failed"
assert "annotations" not in pvc["metadata"], "PostgreSQL manifest contract failed"
assert "volumeAttributesClassName" not in pvc["spec"], "PostgreSQL manifest contract failed"' \
  --set storage.mode=postgres --set postgresql.enabled=true

check_workload "postgresql: extra arguments and PVC annotations render verbatim" \
  'pg = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-postgresql")
pvc = next(d for d in docs if d.get("kind") == "PersistentVolumeClaim")
assert pg["spec"]["template"]["spec"]["containers"][0].get("args") == ["-c", "max_connections=200", "-c", "shared_buffers=256MB"], "PostgreSQL manifest contract failed"
assert pvc["metadata"].get("annotations") == {"example.com/storage-profile": "fast"}, "PostgreSQL manifest contract failed"
assert pg["spec"]["template"]["spec"]["volumes"][0]["persistentVolumeClaim"]["claimName"] == pvc["metadata"]["name"], "PostgreSQL manifest contract failed"' \
  -f "$VALUES_DIR/postgresql-tuning.yaml"

check_workload "postgresql: optional VolumeAttributesClass renders on PVC" \
  'pvc = next(d for d in docs if d.get("kind") == "PersistentVolumeClaim")
assert pvc["spec"].get("volumeAttributesClassName") == "fast-storage", "PostgreSQL manifest contract failed"' \
  --set storage.mode=postgres --set postgresql.enabled=true \
  --set postgresql.primary.persistence.volumeAttributesClassName=fast-storage

check_workload "postgresql: external database has no bundled workload or PVC" \
  'assert not any(d.get("kind") == "PersistentVolumeClaim" or d["metadata"]["name"] == "bifrost-postgresql" for d in docs), "bundled PostgreSQL resources unexpectedly rendered"' \
  -f "$VALUES_DIR/postgresql-tuning.yaml" \
  --set postgresql.external.enabled=true --set postgresql.external.host=postgres.example.com

check_workload "postgresql: disabled persistence has no PVC" \
  'assert not any(d.get("kind") == "PersistentVolumeClaim" for d in docs), "bundled PostgreSQL resources unexpectedly rendered"' \
  -f "$VALUES_DIR/postgresql-tuning.yaml" --set postgresql.primary.persistence.enabled=false

expect_render_failure "postgresql: schema rejects non-string arguments" "extraArgs" \
  --set 'postgresql.primary.extraArgs[0]=42'
expect_render_failure "postgresql: schema rejects non-string PVC annotations" "annotations" \
  --set 'postgresql.primary.persistence.annotations.invalid=42'

# Bundled Redis: metrics.enabled runs a redis_exporter sidecar, and master.extraEnv/envFrom
# reach the Redis container. With both off the pod is unchanged.
REDIS_BUNDLED=(--set vectorStore.enabled=true --set vectorStore.type=redis --set vectorStore.redis.enabled=true)
cat > "$VALUES_DIR/redis-metrics.yaml" << 'VALS'
vectorStore:
  redis:
    master:
      extraEnv:
        - name: REDIS_ARGS
          value: "--maxmemory 400mb"
      envFrom:
        - configMapRef:
            name: redis-tuning
    metrics:
      enabled: true
      port: 9200
      serviceMonitor:
        enabled: true
        interval: 30s
        labels:
          release: kube-prometheus-stack
VALS

check_workload "redis: no exporter, metrics port or ServiceMonitor by default" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
rs = next(d for d in docs if d.get("kind") == "Service" and d["metadata"]["name"] == "bifrost-redis-master")
c = rd["spec"]["template"]["spec"]["containers"]
assert [x["name"] for x in c] == ["redis"], "Redis manifest contract failed: %s" % [x["name"] for x in c]
assert [e["name"] for e in c[0]["env"]] == ["REDIS_PASSWORD", "REDISCLI_AUTH"], "Redis manifest contract failed"
assert c[0]["command"] == ["redis-stack-server", "--dir", "/data", "--requirepass", "$(REDIS_PASSWORD)"], "redis-stack must save to the /data volume: %r" % c[0]["command"]
assert "envFrom" not in c[0] and "annotations" not in rd["spec"]["template"]["metadata"], "Redis manifest contract failed"
assert [p["name"] for p in rs["spec"]["ports"]] == ["redis"], "Redis manifest contract failed"
assert not any(d.get("kind") == "ServiceMonitor" for d in docs), "ServiceMonitor unexpectedly rendered"' \
  "${REDIS_BUNDLED[@]}"

check_workload "redis: extraEnv, envFrom, exporter sidecar, metrics port and ServiceMonitor render" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
rs = next(d for d in docs if d.get("kind") == "Service" and d["metadata"]["name"] == "bifrost-redis-master")
sm = next(d for d in docs if d.get("kind") == "ServiceMonitor")
redis, exporter = rd["spec"]["template"]["spec"]["containers"]
assert [e["name"] for e in redis["env"]] == ["REDIS_PASSWORD", "REDISCLI_AUTH", "REDIS_ARGS"], "Redis manifest contract failed"
assert redis["envFrom"] == [{"configMapRef": {"name": "redis-tuning"}}], "Redis manifest contract failed"
assert redis["command"] == ["sh", "-c", "exec redis-stack-server --dir /data --requirepass \"$REDIS_PASSWORD\" $REDIS_ARGS"], "REDIS_ARGS not wired under auth: %r" % redis["command"]
env = {e["name"]: e for e in exporter["env"]}
assert exporter["name"] == "metrics" and exporter["image"].startswith("oliver006/redis_exporter:"), "Redis manifest contract failed"
assert env["REDIS_ADDR"]["value"] == "redis://localhost:6379" and env["REDIS_EXPORTER_WEB_LISTEN_ADDRESS"]["value"] == ":9200", "Redis manifest contract failed"
assert env["REDIS_PASSWORD"]["valueFrom"]["secretKeyRef"] == {"name": "bifrost-redis", "key": "password"}, "Redis manifest contract failed"
assert env["REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT"]["value"] == "true", "the /scrape endpoint leaks the Redis password and must be off by default"
assert exporter["ports"][0]["containerPort"] == 9200, "Redis manifest contract failed"
assert "readinessProbe" not in exporter, "exporter readiness would gate the Redis Service endpoints"
assert exporter["livenessProbe"]["tcpSocket"] == {"port": "metrics"} and "httpGet" not in exporter["livenessProbe"], "exporter liveness must not call /health: %r" % exporter["livenessProbe"]
assert rd["spec"]["template"]["metadata"]["annotations"] == {"prometheus.io/scrape": "true", "prometheus.io/port": "9200", "prometheus.io/path": "/metrics"}, "Redis manifest contract failed"
assert {"name": "metrics", "port": 9200, "targetPort": "metrics", "protocol": "TCP"} in rs["spec"]["ports"], "Redis manifest contract failed"
assert all(rs["metadata"]["labels"].get(k) == v for k, v in sm["spec"]["selector"]["matchLabels"].items()), "ServiceMonitor does not select the Redis Service"
assert sm["spec"]["endpoints"] == [{"port": "metrics", "path": "/metrics", "interval": "30s"}], "ServiceMonitor contract failed"
assert sm["metadata"]["labels"]["release"] == "kube-prometheus-stack", "ServiceMonitor contract failed"' \
  "${REDIS_BUNDLED[@]}" -f "$VALUES_DIR/redis-metrics.yaml"

check_workload "redis: envFrom alone also starts through the shell, plain redis image uses redis-server" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
redis = rd["spec"]["template"]["spec"]["containers"][0]
assert redis["command"] == ["sh", "-c", "exec redis-server --requirepass \"$REDIS_PASSWORD\" $REDIS_ARGS"], "Redis manifest contract failed: %r" % redis["command"]' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.image.repository=redis --set vectorStore.redis.image.tag=7.2 \
  --set-json 'vectorStore.redis.master.envFrom=[{"secretRef":{"name":"redis-extra"}}]'

check_workload "redis: plain redis image keeps the legacy redis-server command without extra env" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
redis = rd["spec"]["template"]["spec"]["containers"][0]
assert redis["command"] == ["redis-server", "--requirepass", "$(REDIS_PASSWORD)"], "Redis manifest contract failed: %r" % redis["command"]' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.image.repository=redis --set vectorStore.redis.image.tag=7.2

check_workload "redis: auth disabled leaves the image entrypoint, which reads REDIS_ARGS itself" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
redis = rd["spec"]["template"]["spec"]["containers"][0]
assert "command" not in redis, "Redis manifest contract failed: %r" % redis.get("command")' \
  "${REDIS_BUNDLED[@]}" -f "$VALUES_DIR/redis-metrics.yaml" --set vectorStore.redis.auth.enabled=false

check_workload "redis: metrics.enabled alone falls back to the built-in exporter defaults" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
rs = next(d for d in docs if d.get("kind") == "Service" and d["metadata"]["name"] == "bifrost-redis-master")
exporter = rd["spec"]["template"]["spec"]["containers"][1]
assert exporter["image"] == "oliver006/redis_exporter:v1.97.0" and exporter["imagePullPolicy"] == "IfNotPresent", "exporter image default changed: %r" % exporter["image"]
assert exporter["ports"][0]["containerPort"] == 9121 and {e["name"]: e.get("value") for e in exporter["env"]}["REDIS_EXPORTER_WEB_LISTEN_ADDRESS"] == ":9121", "exporter port default changed"
assert "resources" not in exporter, "unset resources must not render: %r" % exporter.get("resources")
assert rd["spec"]["template"]["metadata"]["annotations"]["prometheus.io/port"] == "9121", "Redis manifest contract failed"
assert {"name": "metrics", "port": 9121, "targetPort": "metrics", "protocol": "TCP"} in rs["spec"]["ports"], "Redis manifest contract failed"
assert not any(d.get("kind") == "ServiceMonitor" for d in docs), "ServiceMonitor rendered without being enabled"' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true

check_workload "redis: exporter basic auth keeps a liveness probe that needs no credentials" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
exporter = rd["spec"]["template"]["spec"]["containers"][1]
env = [e["name"] for e in exporter["env"]]
assert "REDIS_EXPORTER_BASIC_AUTH_USERNAME" in env and "REDIS_EXPORTER_BASIC_AUTH_PASSWORD" in env, "basic auth env not passed: %r" % env
assert exporter["livenessProbe"]["tcpSocket"] == {"port": "metrics"}, "liveness would hit /health without credentials: %r" % exporter["livenessProbe"]' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true \
  --set-json 'vectorStore.redis.metrics.extraEnv=[{"name":"REDIS_EXPORTER_BASIC_AUTH_USERNAME","value":"u"},{"name":"REDIS_EXPORTER_BASIC_AUTH_PASSWORD","value":"p"}]'

check_workload "redis: metrics.extraEnv can turn /scrape back on, after the chart default" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
names = [e["name"] for e in rd["spec"]["template"]["spec"]["containers"][1]["env"]]
vals = [e.get("value") for e in rd["spec"]["template"]["spec"]["containers"][1]["env"] if e["name"] == "REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT"]
assert vals == ["true", "false"], "user override must come after the default, last one wins: %r" % vals' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true \
  --set-json 'vectorStore.redis.metrics.extraEnv=[{"name":"REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT","value":"false"}]'

check_workload "redis: ServiceMonitor sends exporter basic auth from a Secret" \
  'sm = next(d for d in docs if d.get("kind") == "ServiceMonitor" and d["metadata"]["name"] == "bifrost-redis")
ep = sm["spec"]["endpoints"][0]
assert ep["basicAuth"] == {"username": {"name": "redis-exporter-auth", "key": "username"}, "password": {"name": "redis-exporter-auth", "key": "pass"}}, "ServiceMonitor basicAuth contract failed: %r" % ep.get("basicAuth")' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true \
  --set-json 'vectorStore.redis.metrics.extraEnv=[{"name":"REDIS_EXPORTER_BASIC_AUTH_USERNAME","value":"u"},{"name":"REDIS_EXPORTER_BASIC_AUTH_PASSWORD","value":"p"}]' \
  --set vectorStore.redis.metrics.serviceMonitor.enabled=true \
  --set vectorStore.redis.metrics.serviceMonitor.basicAuth.enabled=true \
  --set vectorStore.redis.metrics.serviceMonitor.basicAuth.existingSecret=redis-exporter-auth \
  --set vectorStore.redis.metrics.serviceMonitor.basicAuth.passwordKey=pass

check_workload "redis: ServiceMonitor sends no basicAuth unless enabled" \
  'sm = next(d for d in docs if d.get("kind") == "ServiceMonitor" and d["metadata"]["name"] == "bifrost-redis")
assert "basicAuth" not in sm["spec"]["endpoints"][0], "basicAuth rendered without being enabled"' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true --set vectorStore.redis.metrics.serviceMonitor.enabled=true

expect_render_failure "redis: ServiceMonitor basicAuth requires existingSecret" "existingSecret" \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.metrics.enabled=true --set vectorStore.redis.metrics.serviceMonitor.enabled=true \
  --set vectorStore.redis.metrics.serviceMonitor.basicAuth.enabled=true

check_workload "redis: exporter carries no password when auth is disabled" \
  'rd = next(d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == "bifrost-redis-master")
exporter = rd["spec"]["template"]["spec"]["containers"][1]
assert [e["name"] for e in exporter["env"]] == ["REDIS_ADDR", "REDIS_EXPORTER_WEB_LISTEN_ADDRESS", "REDIS_EXPORTER_DISABLE_SCRAPE_ENDPOINT"], "Redis manifest contract failed"' \
  "${REDIS_BUNDLED[@]}" --set vectorStore.redis.auth.enabled=false --set vectorStore.redis.metrics.enabled=true

check_workload "redis: external Redis renders no bundled workload or ServiceMonitor" \
  'assert not any(d["metadata"]["name"].startswith("bifrost-redis") or d.get("kind") == "ServiceMonitor" for d in docs), "bundled Redis resources unexpectedly rendered"' \
  "${REDIS_BUNDLED[@]}" -f "$VALUES_DIR/redis-metrics.yaml" \
  --set vectorStore.redis.external.enabled=true --set vectorStore.redis.external.host=redis.example.com

expect_render_failure "redis: schema rejects an extraEnv entry without a name" "name" \
  --set-json 'vectorStore.redis.master.extraEnv=[{"value":"x"}]'
expect_render_failure "redis: schema rejects an out-of-range metrics port" "port" \
  --set vectorStore.redis.metrics.port=70000

# token_exchange in config.schema.json requires client_id unless use_idp_credentials is true or
# the profile is id_jag; the values schema must refuse what config.json validation would.
TOKEN_EXCHANGE_CLIENT=(
  --set bifrost.mcp.enabled=true
  --set 'bifrost.mcp.clientConfigs[0].name=te'
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http'
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://mcp.example.com/mcp'
  --set 'bifrost.mcp.clientConfigs[0].authType=token_exchange'
  --set 'bifrost.mcp.clientConfigs[0].tokenExchange.audience=https://auth.example.com'
)
expect_render_failure "mcp tokenExchange: schema requires clientId without useIdpCredentials or id_jag" "allOf" \
  "${TOKEN_EXCHANGE_CLIENT[@]}"
expect_render_failure "mcp tokenExchange: schema treats a blank clientId as unset" "allOf" \
  "${TOKEN_EXCHANGE_CLIENT[@]}" \
  --set-string 'bifrost.mcp.clientConfigs[0].tokenExchange.clientId= '
test_template "mcp tokenExchange: clientId satisfies the default profile" \
  "${TOKEN_EXCHANGE_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].tokenExchange.clientId=exchange-app'
test_template "mcp tokenExchange: useIdpCredentials needs no clientId" \
  "${TOKEN_EXCHANGE_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].tokenExchange.useIdpCredentials=true'
test_template "mcp tokenExchange: id_jag needs resourceClientId, not clientId" \
  "${TOKEN_EXCHANGE_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].tokenExchange.profile=id_jag' \
  --set 'bifrost.mcp.clientConfigs[0].tokenExchange.resourceClientId=bifrost-client'

# client_credentials and aws_sigv4 render under their config.schema.json keys, and the values schema
# plus the template guards refuse what config.schema.json refuses.
CC_CLIENT=(
  --set bifrost.mcp.enabled=true
  --set 'bifrost.mcp.clientConfigs[0].name=cc'
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http'
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://mcp.example.com/mcp'
  --set 'bifrost.mcp.clientConfigs[0].authType=client_credentials'
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientId=bifrost-app'
)
check_config "mcp clientCredentials: the block renders under client_credentials" \
  'c = cfg["mcp"]["client_configs"][0]["client_credentials"]
assert c == {"client_id": "bifrost-app", "client_secret": "env.CC_SECRET", "token_url": "https://auth.example.com/token", "scopes": ["read"]}, c' \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.tokenUrl=https://auth.example.com/token' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.scopes[0]=read'
check_config "mcp clientCredentials: a blank secret beside a key is not rendered" \
  'c = cfg["mcp"]["client_configs"][0]["client_credentials"]
assert "client_secret" not in c and c["private_key"] == "env.CC_KEY", c' \
  "${CC_CLIENT[@]}" \
  --set-string 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret= ' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.privateKey=env.CC_KEY'
check_config "mcp clientCredentials: an explicitly empty resource renders as empty" \
  'c = cfg["mcp"]["client_configs"][0]["client_credentials"]
assert c.get("resource") == "", c' \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set-string 'bifrost.mcp.clientConfigs[0].clientCredentials.resource='
check_config "mcp clientCredentials: audience renders into audience" \
  'c = cfg["mcp"]["client_configs"][0]["client_credentials"]
assert c.get("audience") == "https://api.example.com/mcp", c' \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.audience=https://api.example.com/mcp'
check_config "mcp clientCredentials: an omitted resource is left out" \
  'c = cfg["mcp"]["client_configs"][0]["client_credentials"]
assert "resource" not in c, c' \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET'
expect_render_failure "mcp clientCredentials: schema requires the block for its auth type" "clientCredentials" \
  --set bifrost.mcp.enabled=true \
  --set 'bifrost.mcp.clientConfigs[0].name=cc' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://mcp.example.com/mcp' \
  --set 'bifrost.mcp.clientConfigs[0].authType=client_credentials'
expect_render_failure "mcp clientCredentials: schema refuses a secret and a key together" "clientCredentials': 'not' failed" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.privateKey=env.CC_KEY'
expect_render_failure "mcp clientCredentials: schema requires a secret or a key" "anyOf" \
  "${CC_CLIENT[@]}"
expect_render_failure "mcp clientCredentials: schema refuses the block on another auth type" "clientConfigs/0': 'not' failed" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].authType=headers'
expect_render_failure "mcp clientCredentials: schema refuses authMethod with a private key" "missing property 'clientSecret'" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.privateKey=env.CC_KEY' \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.authMethod=client_secret_post'
for opt in keyId=k1 signingAlgorithm=RS256 assertionAudience=https://auth.example.com; do
  expect_render_failure "mcp clientCredentials: schema refuses ${opt%%=*} with a client secret" "missing property 'privateKey'" \
    "${CC_CLIENT[@]}" \
    --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
    --set "bifrost.mcp.clientConfigs[0].clientCredentials.${opt}"
done
test_template "mcp clientCredentials: an empty authMethod and signingAlgorithm leave a private key valid" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.privateKey=env.CC_KEY' \
  --set-string 'bifrost.mcp.clientConfigs[0].clientCredentials.authMethod=' \
  --set-string 'bifrost.mcp.clientConfigs[0].clientCredentials.signingAlgorithm='
expect_render_failure "mcp clientCredentials: refused on stdio" "value must be one of 'none', 'headers', 'oauth'" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=stdio' \
  --set 'bifrost.mcp.clientConfigs[0].stdioConfig.command=npx'
expect_render_failure "mcp clientCredentials: refused on openapi" "value must be one of 'none', 'headers', 'per_user_headers', 'aws_sigv4'" \
  "${CC_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].clientCredentials.clientSecret=env.CC_SECRET' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=openapi' \
  --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json'

SIGV4_CLIENT=(
  --set bifrost.mcp.enabled=true
  --set 'bifrost.mcp.clientConfigs[0].name=sigv4'
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http'
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp'
  --set 'bifrost.mcp.clientConfigs[0].authType=aws_sigv4'
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.region=us-east-1'
)
check_config "mcp awsSigV4: the block renders under aws_sigv4" \
  'c = cfg["mcp"]["client_configs"][0]["aws_sigv4"]
assert c == {"region": "us-east-1", "service": "aws-mcp", "role_arn": "arn:aws:iam::123456789012:role/gateway", "external_id": "env.EXT_ID", "session_name": "bifrost-mcp"}, c' \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.service=aws-mcp' \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.roleArn=arn:aws:iam::123456789012:role/gateway' \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.externalId=env.EXT_ID' \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.sessionName=bifrost-mcp'
check_config "mcp awsSigV4: an empty sessionName is the documented default and is not rendered" \
  'c = cfg["mcp"]["client_configs"][0]["aws_sigv4"]
assert c == {"region": "us-east-1", "role_arn": "arn:aws:iam::123456789012:role/gateway"}, c' \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.roleArn=arn:aws:iam::123456789012:role/gateway' \
  --set-string 'bifrost.mcp.clientConfigs[0].awsSigV4.sessionName='
test_template "mcp awsSigV4: allowed on openapi" \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=openapi' \
  --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json'
expect_render_failure "mcp awsSigV4: schema requires the block for its auth type" "awsSigV4" \
  --set bifrost.mcp.enabled=true \
  --set 'bifrost.mcp.clientConfigs[0].name=sigv4' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp' \
  --set 'bifrost.mcp.clientConfigs[0].authType=aws_sigv4'
expect_render_failure "mcp awsSigV4: schema refuses the block on another auth type" "clientConfigs/0': 'not' failed" \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].authType=headers'
expect_render_failure "mcp awsSigV4: schema refuses externalId without roleArn" "properties 'roleArn' required" \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.externalId=ext'
expect_render_failure "mcp awsSigV4: schema refuses a roleArn that is not a role" "awsSigV4/roleArn'" \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].awsSigV4.roleArn=arn:aws:iam::123456789012:user/alice'
expect_render_failure "mcp awsSigV4: refused on stdio" "value must be one of 'none', 'headers', 'oauth'" \
  "${SIGV4_CLIENT[@]}" \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=stdio' \
  --set 'bifrost.mcp.clientConfigs[0].stdioConfig.command=npx'

# connection_type "openapi" builds an MCP server from an OpenAPI/Swagger document. Every
# openapiConfig field must render under its config.schema.json key, and the values schema plus
# the template guards must refuse what config.schema.json refuses.
cat > "$VALUES_DIR/mcp-openapi.yaml" << 'VALS'
bifrost:
  mcp:
    enabled: true
    clientConfigs:
      - name: web_search
        connectionType: openapi
        authType: headers
        headers:
          X-Team: platform
        openapiConfig:
          specUrl: "https://searxng.example.com/openapi.json"
          baseUrl: "https://searxng.example.com"
          securityCredentials:
            apiKeyAuth:
              value: "env.SEARXNG_API_KEY"
            basicAuth:
              username: "svc"
              password: "env.SEARXNG_PASSWORD"
          includeDeprecated: true
          maxResponseBytes: 131072
        toolsToExecute: ["*"]
      - name: inline_spec
        connectionType: openapi
        openapiConfig:
          spec: |
            openapi: 3.0.3
            info: {title: Inline, version: "1"}
            paths: {}
      - name: file_spec
        connectionType: openapi
        authType: per_user_headers
        perUserHeaderKeys: ["Authorization"]
        openapiConfig:
          specFile: "specs/petstore.yaml"
          includeDeprecated: false
          maxResponseBytes: 0
VALS
OPENAPI_CLIENT=(
  --set bifrost.mcp.enabled=true
  --set 'bifrost.mcp.clientConfigs[0].name=oa'
  --set 'bifrost.mcp.clientConfigs[0].connectionType=openapi'
)

check_config "mcp openapi: every openapiConfig field renders under its openapi_config key" \
  'cc = cfg["mcp"]["client_configs"]
assert cc[0]["connection_type"] == "openapi", cc[0]
assert cc[0]["auth_type"] == "headers", cc[0]
assert cc[0]["headers"] == {"X-Team": "platform"}, cc[0]
assert cc[0]["openapi_config"] == {
    "spec_url": "https://searxng.example.com/openapi.json",
    "base_url": "https://searxng.example.com",
    "security_credentials": {
        "apiKeyAuth": {"value": "env.SEARXNG_API_KEY"},
        "basicAuth": {"username": "svc", "password": "env.SEARXNG_PASSWORD"},
    },
    "include_deprecated": True,
    "max_response_bytes": 131072,
}, "openapi_config changed: %r" % cc[0]["openapi_config"]
assert cc[1]["openapi_config"] == {"spec": "openapi: 3.0.3\ninfo: {title: Inline, version: \"1\"}\npaths: {}\n"}, "inline spec changed: %r" % cc[1]["openapi_config"]
assert "auth_type" not in cc[1], "auth_type rendered without being set: %r" % cc[1]
assert cc[2]["openapi_config"] == {"spec_file": "specs/petstore.yaml", "include_deprecated": False, "max_response_bytes": 0}, "spec_file client changed: %r" % cc[2]["openapi_config"]
assert cc[2]["auth_type"] == "per_user_headers" and cc[2]["per_user_header_keys"] == ["Authorization"], cc[2]
for c in cc:
    for k in ("connection_string", "stdio_config", "tls_config"):
        assert k not in c, "%s rendered on openapi client %s" % (k, c["name"])' \
  -f "$VALUES_DIR/mcp-openapi.yaml"

# The values schema refuses what config.schema.json refuses.
expect_render_failure "mcp openapi: schema requires openapiConfig" "allOf" \
  "${OPENAPI_CLIENT[@]}"
expect_render_failure "mcp openapi: schema requires spec, specFile or specUrl" "anyOf" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.baseUrl=https://api.example.com'
expect_render_failure "mcp openapi: schema refuses oauth auth" "allOf" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json' \
  --set 'bifrost.mcp.clientConfigs[0].authType=oauth'
expect_render_failure "mcp openapi: schema refuses token_exchange auth" "allOf" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json' \
  --set 'bifrost.mcp.clientConfigs[0].authType=token_exchange'
expect_render_failure "mcp openapi: schema refuses a non-http specUrl" "specUrl" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=ftp://api.example.com/openapi.json'
expect_render_failure "mcp openapi: schema refuses a credential userinfo baseUrl" "baseUrl" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json' \
  --set 'bifrost.mcp.clientConfigs[0].openapiConfig.baseUrl=https://user:pass@api.example.com'
expect_render_failure "mcp openapi: schema refuses unknown openapiConfig fields" "additional" \
  "${OPENAPI_CLIENT[@]}" --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json' \
  --set 'bifrost.mcp.clientConfigs[0].openapiConfig.spec_url=https://api.example.com/openapi.json'
expect_render_failure "mcp openapi: schema refuses openapiConfig on an http client" "allOf" \
  --set bifrost.mcp.enabled=true --set 'bifrost.mcp.clientConfigs[0].name=h' \
  --set 'bifrost.mcp.clientConfigs[0].connectionType=http' \
  --set 'bifrost.mcp.clientConfigs[0].httpConfig.url=https://mcp.example.com/mcp' \
  --set 'bifrost.mcp.clientConfigs[0].openapiConfig.specUrl=https://api.example.com/openapi.json'

# Every identity provider inherits crossAppAccess, tokenExchangeHosts and
# accessProfileResolutionStrategy from the enterprise ProvisioningConfig; the chart passes
# scim.config through, so the values schema is what has to accept them.
OKTA_SCIM=(
  --set bifrost.scim.enabled=true
  --set bifrost.scim.provider=okta
  --set bifrost.scim.config.issuerUrl=https://acme.okta.com/oauth2/default
  --set bifrost.scim.config.clientId=bifrost
  --set bifrost.scim.config.clientSecret=env.OKTA_CLIENT_SECRET
)
check_config "scim: Cross App Access, token exchange hosts and access profile strategy render" \
  'c = cfg["scim_config"]["config"]
assert c["crossAppAccess"] == {"enabled": True, "accessTokenTtl": 3600, "provisionUsers": False}, "crossAppAccess changed: %r" % c.get("crossAppAccess")
assert c["tokenExchangeHosts"] == ["auth.example.com", "login.example.com:8443"], "tokenExchangeHosts changed: %r" % c.get("tokenExchangeHosts")
assert c["accessProfileResolutionStrategy"] == "order", "accessProfileResolutionStrategy changed: %r" % c.get("accessProfileResolutionStrategy")
assert c["syncAllUsers"] is False, "syncAllUsers false was dropped: %r" % c.get("syncAllUsers")' \
  "${OKTA_SCIM[@]}" \
  --set bifrost.scim.config.crossAppAccess.enabled=true \
  --set bifrost.scim.config.crossAppAccess.accessTokenTtl=3600 \
  --set bifrost.scim.config.crossAppAccess.provisionUsers=false \
  --set 'bifrost.scim.config.tokenExchangeHosts[0]=auth.example.com' \
  --set 'bifrost.scim.config.tokenExchangeHosts[1]=login.example.com:8443' \
  --set bifrost.scim.config.accessProfileResolutionStrategy=order \
  --set bifrost.scim.config.syncAllUsers=false
expect_render_failure "scim: schema rejects a crossAppAccess accessTokenTtl under 60 seconds" "accessTokenTtl" \
  "${OKTA_SCIM[@]}" \
  --set bifrost.scim.config.crossAppAccess.accessTokenTtl=30
expect_render_failure "scim: schema rejects a URL in tokenExchangeHosts" "tokenExchangeHosts" \
  "${OKTA_SCIM[@]}" \
  --set 'bifrost.scim.config.tokenExchangeHosts[0]=https://auth.example.com'

# minSessionDuration is the shared session floor; every provider's schema branch must accept it
# and pass it through, and the chart renders scim_config even with SCIM disabled.
scim_provider_args() {
  case $1 in
    okta) echo "--set bifrost.scim.config.issuerUrl=https://acme.okta.com/oauth2/default" ;;
    entra) echo "--set bifrost.scim.config.tenantId=00000000-0000-0000-0000-000000000000" ;;
    keycloak) echo "--set bifrost.scim.config.serverUrl=https://keycloak.company.com --set bifrost.scim.config.realm=bifrost" ;;
    zitadel) echo "--set bifrost.scim.config.domain=acme.zitadel.cloud" ;;
    google) echo "--set bifrost.scim.config.domain=company.com" ;;
    sailpoint) echo "--set bifrost.scim.config.product=isc --set bifrost.scim.config.tenant=acme" ;;
    generic) echo "--set bifrost.scim.config.issuerUrl=https://idp.company.com" ;;
  esac
}
for provider in okta entra keycloak zitadel google sailpoint generic; do
  # shellcheck disable=SC2046 # the provider args are split into separate --set flags on purpose
  check_config "scim: $provider renders minSessionDuration" \
    'assert cfg["scim_config"]["config"]["minSessionDuration"] == "8h", "minSessionDuration changed: %r" % cfg["scim_config"]["config"].get("minSessionDuration")' \
    --set bifrost.scim.enabled=true --set bifrost.scim.provider="$provider" \
    --set bifrost.scim.config.clientId=bifrost --set bifrost.scim.config.clientSecret=env.SCIM_CLIENT_SECRET \
    $(scim_provider_args "$provider") \
    --set bifrost.scim.config.minSessionDuration=8h
done
check_config "scim: minSessionDuration renders with SCIM disabled" \
  'assert cfg["scim_config"]["enabled"] is False, "scim_config.enabled changed: %r" % cfg["scim_config"].get("enabled")
assert cfg["scim_config"]["config"]["minSessionDuration"] == "1d", "minSessionDuration changed: %r" % cfg["scim_config"]["config"].get("minSessionDuration")' \
  --set bifrost.scim.enabled=false --set bifrost.scim.provider=okta \
  --set bifrost.scim.config.minSessionDuration=1d
expect_render_failure "scim: schema rejects a malformed minSessionDuration" "does not match pattern" \
  "${OKTA_SCIM[@]}" \
  --set bifrost.scim.config.minSessionDuration=soon

# Workload identity's additional trusted issuers ride on the SSO provider's config, keyed by
# name: the chart passes them through as declared, and the values schema refuses an issuer the
# gateway would, so the error shows at render time. Workloads are mapped to service accounts in
# the dashboard, so there is nothing else to render.
WI='bifrost.scim.config.workloadIdentity.additionalTrustedIssuers'
check_config "scim: workload identity trusted issuers render as declared" \
  'issuers = cfg["scim_config"]["config"]["workloadIdentity"]["additionalTrustedIssuers"]
assert [i["name"] for i in issuers] == ["AWS prod", "Okta workloads"], "issuers changed: %r" % issuers
assert issuers[0] == {"name": "AWS prod", "kind": "aws", "issuerUrl": "https://abc.tokens.sts.global.api.aws", "audiences": ["https://bifrost.example"]}, "aws issuer changed: %r" % issuers[0]
assert issuers[1]["machineCheck"] == {"kind": "claim_prefix", "claim": "preferred_username", "value": "service-account-"}, "machine check changed: %r" % issuers[1]
assert "workload_identity" not in cfg, "config.json must not carry workload identity mappings"' \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].name=AWS prod" --set "$WI[0].kind=aws" \
  --set "$WI[0].issuerUrl=https://abc.tokens.sts.global.api.aws" --set "$WI[0].audiences[0]=https://bifrost.example" \
  --set "$WI[1].name=Okta workloads" --set "$WI[1].kind=generic" \
  --set "$WI[1].issuerUrl=https://acme.okta.com/oauth2/default" --set "$WI[1].audiences[0]=api://bifrost" \
  --set "$WI[1].identityClaim=azp" --set "$WI[1].machineCheck.kind=claim_prefix" \
  --set "$WI[1].machineCheck.claim=preferred_username" --set "$WI[1].machineCheck.value=service-account-"
expect_render_failure "scim: schema rejects a trusted issuer with an id, since issuers are known by name" "additional properties 'id' not allowed" \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].id=aws-prod" --set "$WI[0].name=AWS prod" --set "$WI[0].kind=aws" \
  --set "$WI[0].issuerUrl=https://abc.tokens.sts.global.api.aws" --set "$WI[0].audiences[0]=a"
expect_render_failure "scim: schema rejects an empty claim_prefix, which would match people's tokens" "machineCheck/value" \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].name=Okta" --set "$WI[0].kind=generic" --set "$WI[0].issuerUrl=https://acme.okta.com/oauth2/default" \
  --set "$WI[0].audiences[0]=a" --set "$WI[0].identityClaim=azp" \
  --set "$WI[0].machineCheck.kind=claim_prefix" --set "$WI[0].machineCheck.claim=preferred_username" --set "$WI[0].machineCheck.value="
expect_render_failure "scim: schema rejects a generic trusted issuer without its identity claim" "missing property 'identityClaim'" \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].name=Okta" --set "$WI[0].kind=generic" --set "$WI[0].issuerUrl=https://acme.okta.com/oauth2/default" \
  --set "$WI[0].audiences[0]=a" --set "$WI[0].machineCheck.kind=any"
expect_render_failure "scim: schema rejects a trusted issuer URL with a query" "issuerUrl" \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].name=X" --set "$WI[0].kind=aws" --set "$WI[0].issuerUrl=https://idp.example/?" --set "$WI[0].audiences[0]=a"
expect_render_failure "scim: schema rejects a trusted issuer URL with user info" "issuerUrl" \
  "${OKTA_SCIM[@]}" \
  --set "$WI[0].name=X" --set "$WI[0].kind=aws" --set "$WI[0].issuerUrl=https://u:p@idp.example" --set "$WI[0].audiences[0]=a"

# Relays render as top-level relays exactly as declared, and relay_grants reach virtual keys,
# projects and access profiles, as declared: an explicit relay_grants: [] stays in the rendered key
# (the key hash records it) and an omitted one stays omitted.
cat > "$VALUES_DIR/relay-values.yaml" << 'VALS'
bifrost:
  relays:
    - name: tavily
      base_url: "https://api.tavily.com"
      auth: { type: bearer }
      credential: { value: "env.TAVILY_API_KEY" }
      usage: { cost_per_request: 0.001 }
      routes:
        - { method: POST, path: /search, usage: { units_path: usage.credits, cost_per_unit: 0.008 } }
    - name: textract
      base_url: "https://textract.us-east-1.amazonaws.com"
      auth: { type: aws_sigv4, aws: { service: textract } }
      credential: { aws: { region: us-east-1 } }
      routes:
        - { method: POST, path: /, headers: { X-Amz-Target: "Textract.AnalyzeDocument" } }
  governance:
    virtualKeys:
      - { id: vk-search, name: search, relay_grants: [{ relay_name: tavily }] }
      - { id: vk-cleared, name: cleared, relay_grants: [] }
      - { id: vk-plain, name: plain }
    projects:
      - { name: research, access_rule: union, relay_grants: [{ relay_name: textract }] }
  accessProfiles:
    - { name: analysts, relay_grants: [{ relay_name: tavily }] }
VALS
check_config "relays: rendered as declared with grants on keys, projects and access profiles" \
  'assert [r["name"] for r in cfg["relays"]] == ["tavily", "textract"], "relays changed: %r" % cfg.get("relays")
assert cfg["relays"][0]["credential"] == {"value": "env.TAVILY_API_KEY"}, "credential changed: %r" % cfg["relays"][0]
assert cfg["relays"][1]["auth"] == {"type": "aws_sigv4", "aws": {"service": "textract"}}, "auth changed: %r" % cfg["relays"][1]
vks = {k["id"]: k for k in cfg["governance"]["virtual_keys"]}
assert vks["vk-search"]["relay_grants"] == [{"relay_name": "tavily"}], "grants dropped: %r" % vks["vk-search"]
assert vks["vk-cleared"]["relay_grants"] == [], "relay_grants: [] must render to clear grants: %r" % vks["vk-cleared"]
assert "relay_grants" not in vks["vk-plain"], "an omitted relay_grants must stay omitted: %r" % vks["vk-plain"]
assert cfg["governance"]["projects"][0]["relay_grants"] == [{"relay_name": "textract"}], "project grants: %r" % cfg["governance"]["projects"]
assert cfg["access_profiles"][0]["relay_grants"] == [{"relay_name": "tavily"}], "profile grants: %r" % cfg["access_profiles"]' \
  -f "$VALUES_DIR/relay-values.yaml"
check_config "relays: an explicit empty list renders, so source of truth prunes stored relays" \
  'assert cfg["relays"] == [], "relays: [] must render: %r" % cfg.get("relays")' \
  --set-json 'bifrost.relays=[]'
check_config "relays: omitted by default, leaving stored relays alone" \
  'assert "relays" not in cfg, "relays rendered without being configured: %r" % cfg.get("relays")'
expect_render_failure "relays: a repeated name is refused" "used by more than one relay" \
  --set 'bifrost.relays[0].name=tavily' --set 'bifrost.relays[0].base_url=https://a.example.com' \
  --set 'bifrost.relays[1].name=tavily' --set 'bifrost.relays[1].base_url=https://b.example.com'
expect_render_failure "relays: schema rejects an invalid name" "name" \
  --set 'bifrost.relays[0].name=has space' --set 'bifrost.relays[0].base_url=https://a.example.com'
expect_render_failure "relays: schema rejects an unknown auth type" "type" \
  --set 'bifrost.relays[0].name=tavily' --set 'bifrost.relays[0].base_url=https://a.example.com' \
  --set 'bifrost.relays[0].auth.type=oauth'
expect_render_failure "relays: schema requires base_url" "base_url" \
  --set 'bifrost.relays[0].name=tavily'
expect_render_failure "relays: schema rejects a relay grant without relay_name" "relay_name" \
  --set 'bifrost.governance.virtualKeys[0].id=vk' --set 'bifrost.governance.virtualKeys[0].name=vk' \
  --set-json 'bifrost.governance.virtualKeys[0].relay_grants=[{"name":"tavily"}]'

# Model routers, with their targets and routing, render as a top-level section exactly as declared,
# and render nothing when unset or empty, so existing installs keep their stored routers.
cat > "$VALUES_DIR/model-router-values.yaml" << 'VALS'
bifrost:
  modelRouters:
    - id: general
      name: General
      semantic: { provider: openai, embedding_model: text-embedding-3-small }
      session: { enabled: true }
      keywords: { simple_keywords: ["what is a mutex?"], medium_keywords: ["add api-key auth."], complex_keywords: ["design a migration."] }
    - id: support
      name: Support
      description: Classifies support traffic
      classifier: decision
      decision: { provider: typesafe, model: jev-latest }
      keywords: { simple_keywords: ["reset my password"], medium_keywords: ["invoice question"], complex_keywords: ["SSO migration"] }
      targets:
        - { tier: SIMPLE, provider: openai, model: gpt-4o-mini, weight: 1 }
        - { tier: COMPLEX, provider: anthropic, model: claude-sonnet-4-5, key_id: k-1, weight: 1, fallbacks: ["openai/gpt-4o", { provider: azure, model: gpt-4o, provider_key_name: azure-eu }] }
      routing: { enabled: true, scope: team, scope_id: team-1, priority: 2 }
    - id: assistant
      name: Assistant
      classifier: llm
      llm: { provider: openai, model: gpt-4o-mini }
      keywords: { simple_keywords: ["s"], medium_keywords: ["m"], complex_keywords: ["c"] }
      routing: { enabled: true, cel_expression: "model == 'support-assistant'", priority: 0 }
VALS
check_config "model routers: model_routers render as declared, with targets and routing" \
  'routers = cfg["model_routers"]
assert [r["id"] for r in routers] == ["general", "support", "assistant"], "model_routers changed: %r" % routers
assert routers[0]["semantic"] == {"provider": "openai", "embedding_model": "text-embedding-3-small"}, "semantic changed: %r" % routers[0]
assert "targets" not in routers[0] and "routing" not in routers[0], "a router without targets or routing rendered them: %r" % routers[0]
assert routers[1]["description"] == "Classifies support traffic" and routers[1]["classifier"] == "decision", "router fields dropped: %r" % routers[1]
assert routers[1]["targets"][1] == {"tier": "COMPLEX", "provider": "anthropic", "model": "claude-sonnet-4-5", "key_id": "k-1", "weight": 1, "fallbacks": ["openai/gpt-4o", {"provider": "azure", "model": "gpt-4o", "provider_key_name": "azure-eu"}]}, "target changed: %r" % routers[1]["targets"][1]
assert routers[1]["routing"] == {"enabled": True, "scope": "team", "scope_id": "team-1", "priority": 2}, "scoped routing changed: %r" % routers[1].get("routing")
assert routers[2]["classifier"] == "llm" and routers[2]["llm"] == {"provider": "openai", "model": "gpt-4o-mini"}, "llm router changed: %r" % routers[2]
assert routers[2]["routing"] == {"enabled": True, "cel_expression": "model == '"'"'support-assistant'"'"'", "priority": 0}, "routing condition changed: %r" % routers[2].get("routing")
assert "complexity_analyzer_config" not in cfg.get("governance", {}), "model routers must not render the complexity config"' \
  -f "$VALUES_DIR/model-router-values.yaml"
check_config "model routers: omitted by default, leaving stored routers alone" \
  'assert "model_routers" not in cfg, "rendered without being configured: %r" % cfg.get("model_routers")'
check_config "model routers: an explicit empty list renders [] so source-of-truth installs can prune" \
  'assert cfg.get("model_routers") == [], "empty list not rendered: %r" % cfg.get("model_routers")' \
  --set-json 'bifrost.modelRouters=[]'
expect_render_failure "model routers: schema requires keywords" "keywords" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support"}]'
expect_render_failure "model routers: schema rejects an unknown router field" "additional properties" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"modelRouterId":"x"}]'
check_config "model routers: a router's phrase suggestion settings render under it" \
  'assert cfg["model_routers"][0]["suggestions"] == {"enabled": False, "lookback_days": 7}, "suggestions changed: %r" % cfg["model_routers"][0].get("suggestions")' \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","suggestions":{"enabled":false,"lookback_days":7},"keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]}}]'
expect_render_failure "model routers: schema rejects an unknown tier" "tier" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"targets":[{"tier":"HARD","model":"m","weight":1}]}]'
expect_render_failure "model routers: schema rejects a target that sets neither provider nor model" "provider" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"targets":[{"tier":"SIMPLE","weight":1}]}]'
expect_render_failure "model routers: schema rejects a target whose only value is a blank provider" "provider" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"targets":[{"tier":"SIMPLE","provider":" ","weight":1}]}]'
expect_render_failure "model routers: schema rejects a whitespace-only suggestion provider" "provider" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"suggestions":{"enabled":false,"provider":" ","model":"gpt-4.1-mini"}}]'
expect_render_failure "model routers: schema rejects a whitespace-only suggestion tier provider" "provider" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"suggestions":{"enabled":false,"tier":{"classifier":"llm","provider":" ","model":"gpt-4.1-mini"}}}]'
check_config "model routers: a suggestion tier with only a prompt renders, its classifier left to default to llm" \
  'assert cfg["model_routers"][0]["suggestions"]["tier"] == {"prompt": "Refunds are SIMPLE."}, "tier changed: %r" % cfg["model_routers"][0]["suggestions"].get("tier")' \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"suggestions":{"enabled":false,"tier":{"prompt":"Refunds are SIMPLE."}}}]'
expect_render_failure "model routers: schema requires an llm block for the llm classifier" "llm" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","classifier":"llm","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]}}]'
expect_render_failure "model routers: schema rejects user-scoped routing" "scope" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"routing":{"scope":"user","scope_id":"u-1"}}]'
expect_render_failure "model routers: schema requires scope_id for non-global routing" "scope_id" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"routing":{"enabled":true,"scope":"team"}}]'
expect_render_failure "model routers: schema rejects a negative routing priority" "priority" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"routing":{"priority":-1}}]'
expect_render_failure "model routers: schema rejects an unknown routing field" "additional properties" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"routing":{"model_router_id":"support"}}]'
expect_render_failure "model routers: schema rejects the reserved id defaults" "id" \
  --set-json 'bifrost.modelRouters=[{"id":"defaults","name":"Defaults","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]}}]'
expect_render_failure "model routers: schema rejects enabled suggestions with an llm primary" "allOf" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","classifier":"llm","llm":{"provider":"openai","model":"gpt-4.1-mini"},"keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"},"suggestions":{"enabled":true,"provider":"openai","model":"gpt-4.1-mini"}}]'
expect_render_failure "model routers: schema rejects a whitespace-only name" "name" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"  ","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]}}]'
expect_render_failure "model routers: schema requires semantic for enabled suggestions" "semantic" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"suggestions":{"enabled":true,"provider":"openai","model":"gpt-4.1-mini"}}]'
expect_render_failure "model routers: schema requires a model for enabled suggestions" "llm" \
  --set-json 'bifrost.modelRouters=[{"id":"support","name":"Support","keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"},"suggestions":{"enabled":true}}]'
# Phrase suggestions are set per model router; the complexity config takes none.
expect_render_failure "complexity analyzer: schema rejects suggestions, which only model routers make" "suggestions" \
  --set-json 'bifrost.governance.complexityAnalyzerConfig={"keywords":{"simple_keywords":["a"],"medium_keywords":["b"],"complex_keywords":["c"]},"suggestions":{"enabled":true,"lookback_days":7}}'

# 10. ServiceMonitor
echo ""
echo -e "${CYAN}📊 10/10 - Validating ServiceMonitor Rendering...${NC}"
echo "--------------------------------------------------------"

# check_service_monitor renders the chart and runs a Python assertion against the rendered
# ServiceMonitor, available to the assertion as `sm`, with every rendered Service as `services`.
check_service_monitor() {
  local test_name=$1
  local assertion=$2
  shift 2
  if ! helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 "$@" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  Error output:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
    return
  fi
  local reason
  reason=$(ASSERTION="$assertion" python3 -c '
import os, yaml
docs = [d for d in yaml.safe_load_all(open("/tmp/helm-template-output.yaml")) if d]
sms = [d for d in docs if d.get("kind") == "ServiceMonitor"]
services = [d for d in docs if d.get("kind") == "Service"]
if len(sms) != 1:
    print("expected exactly one ServiceMonitor, got %d" % len(sms))
else:
    sm = sms[0]
    try:
        exec(os.environ["ASSERTION"])
    except AssertionError as e:
        print(e or "assertion failed")
    except Exception as e:
        print("%s: %s" % (type(e).__name__, e))
' 2>&1 || true)
  if [ -z "$reason" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  $reason${NC}"
  fi
}

test_name="serviceMonitor: omitted by default"
if helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 \
  > /tmp/helm-template-output.yaml 2>&1; then
  if grep -q '^kind: ServiceMonitor' /tmp/helm-template-output.yaml; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  ServiceMonitor rendered without being enabled${NC}"
  else
    report_result "$test_name" 0
  fi
else
  report_result "$test_name" 1
  echo -e "${YELLOW}  Error output:${NC}"
  head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
fi

check_service_monitor "serviceMonitor: selects the primary Service and not the SQLite headless Service" \
  'names = [s["metadata"]["name"] for s in services]
assert "bifrost-headless" in names, "expected the SQLite headless Service to render, got %r" % names
labels = sm["spec"]["selector"]["matchLabels"]
matched = [s["metadata"]["name"] for s in services if labels.items() <= s["metadata"]["labels"].items()]
assert matched == ["bifrost"], "selector %r matched %r" % (labels, matched)
e = sm["spec"]["endpoints"][0]
assert (e["port"], e["path"]) == ("http", "/metrics"), "scrape target: %r" % e' \
  --set serviceMonitor.enabled=true

check_service_monitor "serviceMonitor: same-namespace basicAuth inherits the active auth Secret and its keys" \
  'a = sm["spec"]["endpoints"][0]["basicAuth"]
assert sm["metadata"]["namespace"] == "default", "namespace: %r" % sm["metadata"]["namespace"]
assert a["username"] == {"name": "admin-secret", "key": "admin-username"}, "username: %r" % a["username"]
assert a["password"] == {"name": "admin-secret", "key": "admin-password"}, "password: %r" % a["password"]' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.basicAuth.enabled=true \
  --set bifrost.authConfig.existingSecret=admin-secret \
  --set bifrost.authConfig.usernameKey=admin-username \
  --set bifrost.authConfig.passwordKey=admin-password

check_service_monitor "serviceMonitor: governance auth Secret wins over the top-level auth Secret" \
  'a = sm["spec"]["endpoints"][0]["basicAuth"]
assert a["username"] == {"name": "governance-secret", "key": "gov-username"}, "username: %r" % a["username"]
assert a["password"] == {"name": "governance-secret", "key": "gov-password"}, "password: %r" % a["password"]' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.basicAuth.enabled=true \
  --set bifrost.governance.authConfig.isEnabled=true \
  --set bifrost.governance.authConfig.existingSecret=governance-secret \
  --set bifrost.governance.authConfig.usernameKey=gov-username \
  --set bifrost.governance.authConfig.passwordKey=gov-password \
  --set bifrost.authConfig.isEnabled=true \
  --set bifrost.authConfig.existingSecret=top-level-secret \
  --set bifrost.authConfig.usernameKey=top-username \
  --set bifrost.authConfig.passwordKey=top-password

expect_render_failure "serviceMonitor: telemetry metrics_enabled=false is refused" \
  "metrics_enabled is false" \
  --set serviceMonitor.enabled=true \
  --set bifrost.plugins.telemetry.enabled=true \
  --set bifrost.plugins.telemetry.config.metrics_enabled=false

check_service_monitor "serviceMonitor: telemetry metrics_enabled=true renders" \
  'assert sm["spec"]["endpoints"][0]["path"] == "/metrics", "endpoint: %r" % sm["spec"]["endpoints"][0]' \
  --set serviceMonitor.enabled=true \
  --set bifrost.plugins.telemetry.enabled=true \
  --set bifrost.plugins.telemetry.config.metrics_enabled=true

check_service_monitor "serviceMonitor: cross-namespace basicAuth accepts an explicit Secret" \
  'a = sm["spec"]["endpoints"][0]["basicAuth"]
assert sm["metadata"]["namespace"] == "monitoring", "namespace: %r" % sm["metadata"]["namespace"]
assert sm["spec"]["namespaceSelector"]["matchNames"] == ["default"], "namespaceSelector: %r" % sm["spec"]["namespaceSelector"]
assert a["username"] == {"name": "monitoring-secret", "key": "scrape-username"}, "username: %r" % a["username"]
assert a["password"] == {"name": "monitoring-secret", "key": "scrape-password"}, "password: %r" % a["password"]' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.namespace=monitoring \
  --set serviceMonitor.basicAuth.enabled=true \
  --set serviceMonitor.basicAuth.existingSecret=monitoring-secret \
  --set serviceMonitor.basicAuth.usernameKey=scrape-username \
  --set serviceMonitor.basicAuth.passwordKey=scrape-password

check_service_monitor "serviceMonitor: numeric-looking Secret names, keys and namespaces stay strings" \
  'a = sm["spec"]["endpoints"][0]["basicAuth"]
assert a["username"] == {"name": "123", "key": "456"}, "username: %r" % a["username"]
assert a["password"] == {"name": "123", "key": "789"}, "password: %r" % a["password"]
assert sm["metadata"]["namespace"] == "2024", "namespace: %r" % sm["metadata"]["namespace"]
assert sm["spec"]["namespaceSelector"]["matchNames"] == ["42"], "namespaceSelector: %r" % sm["spec"]["namespaceSelector"]' \
  --namespace 42 \
  --set serviceMonitor.enabled=true \
  --set-string serviceMonitor.namespace=2024 \
  --set serviceMonitor.basicAuth.enabled=true \
  --set-string serviceMonitor.basicAuth.existingSecret=123 \
  --set-string serviceMonitor.basicAuth.usernameKey=456 \
  --set-string serviceMonitor.basicAuth.passwordKey=789

expect_render_failure "serviceMonitor: cross-namespace basicAuth requires an explicit Secret" \
  "serviceMonitor.basicAuth.existingSecret must be set explicitly" \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.namespace=monitoring \
  --set serviceMonitor.basicAuth.enabled=true \
  --set bifrost.authConfig.existingSecret=admin-secret

expect_render_failure "serviceMonitor: active inline governance auth rejects the top-level Secret" \
  "active bifrost.governance.authConfig does not use an existing Secret" \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.basicAuth.enabled=true \
  --set bifrost.governance.authConfig.isEnabled=true \
  --set bifrost.governance.authConfig.adminUsername=governance-user \
  --set bifrost.governance.authConfig.adminPassword=governance-pass \
  --set bifrost.authConfig.existingSecret=top-level-secret

expect_render_failure "serviceMonitor: basicAuth and authorization are mutually exclusive" \
  "mutually exclusive" \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.basicAuth.enabled=true \
  --set serviceMonitor.basicAuth.existingSecret=monitoring-secret \
  --set serviceMonitor.authorization.credentials.name=scrape-token \
  --set serviceMonitor.authorization.credentials.key=token

expect_render_failure "serviceMonitor: authorization without credentials is refused" \
  "requires credentials" \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.authorization.type=Bearer

check_service_monitor "serviceMonitor: bearer-token authorization renders without basicAuth" \
  'e = sm["spec"]["endpoints"][0]
assert "basicAuth" not in e, "basicAuth rendered without being enabled: %r" % e["basicAuth"]
assert e["authorization"] == {"type": "Bearer", "credentials": {"name": "scrape-token", "key": "token"}}, "authorization: %r" % e["authorization"]' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.authorization.type=Bearer \
  --set serviceMonitor.authorization.credentials.name=scrape-token \
  --set serviceMonitor.authorization.credentials.key=token

check_service_monitor "serviceMonitor: a short interval does not get a longer default scrapeTimeout" \
  'e = sm["spec"]["endpoints"][0]
assert e["interval"] == "5s", "interval: %r" % e.get("interval")
assert "scrapeTimeout" not in e, "scrapeTimeout rendered by default: %r" % e["scrapeTimeout"]' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.interval=5s

check_service_monitor "serviceMonitor: an explicit scrapeTimeout renders" \
  'e = sm["spec"]["endpoints"][0]
assert e["scrapeTimeout"] == "3s", "scrapeTimeout: %r" % e.get("scrapeTimeout")' \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.interval=5s \
  --set serviceMonitor.scrapeTimeout=3s

check_service_monitor "serviceMonitor: a string additional label renders" \
  'assert sm["metadata"]["labels"]["team"] == "1", "labels: %r" % sm["metadata"]["labels"]' \
  --set serviceMonitor.enabled=true \
  --set-string serviceMonitor.additionalLabels.team=1

expect_render_failure "serviceMonitor: schema rejects a non-string additional label" \
  "additionalLabels" \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.additionalLabels.team=1

check_service_monitor "serviceMonitor: relabelings accept a non-zero hashmod modulus" \
  'r = sm["spec"]["endpoints"][0]["relabelings"][0]
assert (r["action"], r["modulus"]) == ("hashmod", 4), "relabeling: %r" % r' \
  --set serviceMonitor.enabled=true \
  --set-json 'serviceMonitor.relabelings=[{"sourceLabels":["__address__"],"modulus":4,"targetLabel":"__tmp_hash","action":"hashmod"}]'

expect_render_failure "serviceMonitor: schema rejects a zero hashmod modulus" \
  "modulus" \
  --set serviceMonitor.enabled=true \
  --set-json 'serviceMonitor.relabelings=[{"sourceLabels":["__address__"],"modulus":0,"targetLabel":"__tmp_hash","action":"hashmod"}]'

# Client gateways render under oauth2_server_config.gateways; an empty managedSettings is an
# empty policy and must not be dropped, and enabling a gateway without issuerUrl fails.
GW='bifrost.client.oauth2ServerConfig'
check_config "gateways: Claude Code renders under oauth2_server_config.gateways.claude_code" \
  'o = cfg["client"]["oauth2_server_config"]
assert o["gateways"]["claude_code"] == {"enabled": True, "managed_settings": {"permissions": {"deny": ["Bash(rm:*)"]}}}, "claude_code changed: %r" % o.get("gateways")' \
  --set "$GW.issuerUrl=https://bifrost.example.com" --set "$GW.gateways.claudeCode.enabled=true" \
  --set-json "$GW.gateways.claudeCode.managedSettings={\"permissions\":{\"deny\":[\"Bash(rm:*)\"]}}"
check_config "gateways: an empty managedSettings stays an empty policy" \
  'cc = cfg["client"]["oauth2_server_config"]["gateways"]["claude_code"]
assert cc.get("managed_settings") == {}, "empty policy was dropped: %r" % cc' \
  --set "$GW.issuerUrl=https://bifrost.example.com" --set "$GW.gateways.claudeCode.enabled=true" \
  --set-json "$GW.gateways.claudeCode.managedSettings={}"
check_config "gateways: omitted by default" \
  'assert "gateways" not in cfg.get("client", {}).get("oauth2_server_config", {}), "gateways rendered without being set"'
expect_render_failure "gateways: Claude Code requires issuerUrl" "issuerUrl is required" \
  --set "$GW.gateways.claudeCode.enabled=true"
expect_render_failure "gateways: enabled telemetry needs a destination" "destinations" \
  --set "$GW.issuerUrl=https://bifrost.example.com" --set "$GW.gateways.claudeCode.enabled=true" \
  --set "$GW.gateways.claudeCode.telemetry.enabled=true"

# NetworkPolicy: off by default. When enabled, the bundled stores admit only the Bifrost pods,
# the API port is open unless allowExternal is false, and egress is restricted only when
# egress.enabled is set, then allowing DNS, egress.ports, the bundled stores, cluster peers and
# the ports of the external stores configured in the values.
NP='nps = {d["metadata"]["name"]: d for d in docs if d.get("kind") == "NetworkPolicy"}
server = {"app.kubernetes.io/name": "bifrost", "app.kubernetes.io/instance": "bifrost", "app.kubernetes.io/component": "server"}
OPENSHIFT_DNS = [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "openshift-dns"}}}]
egress_ports = lambda np: sorted(p["port"] for rule in np["spec"].get("egress", []) if rule.get("to") != OPENSHIFT_DNS for p in rule.get("ports", []))
'
NP_BUNDLED=(--set networkPolicy.enabled=true --set storage.mode=postgres --set postgresql.enabled=true "${REDIS_BUNDLED[@]}")
check_workload "networkPolicy: omitted by default" \
  'assert not any(d.get("kind") == "NetworkPolicy" for d in docs), "NetworkPolicy rendered without being enabled"'
check_workload "networkPolicy: a release without networkPolicy values (helm upgrade --reuse-values) still renders" \
  'assert not any(d.get("kind") == "NetworkPolicy" for d in docs), "NetworkPolicy rendered without values"' \
  --set networkPolicy=null
check_workload "networkPolicy: enabling it on a release with only networkPolicy.enabled (--reuse-values) uses the defaults" \
  "$NP"'
spec = nps["bifrost"]["spec"]
assert spec["policyTypes"] == ["Ingress"], "policy types: %r" % spec["policyTypes"]
assert spec["ingress"] == [{"ports": [{"port": 8080, "protocol": "TCP"}]}], "API rule: %r" % spec["ingress"]' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=null --set networkPolicy.ingressFrom=null --set networkPolicy.egress=null
check_workload "networkPolicy: egress.enabled alone (--reuse-values) keeps the default TCP 443 rule" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 443], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set networkPolicy.egress.ports=null --set networkPolicy.egress.to=null
check_workload "networkPolicy: API open to all, bundled stores only from Bifrost, egress left alone" \
  "$NP"'
assert sorted(nps) == ["bifrost", "bifrost-database", "bifrost-redis"], "unexpected policies: %r" % sorted(nps)
spec = nps["bifrost"]["spec"]
assert spec["policyTypes"] == ["Ingress"], "egress restricted by default: %r" % spec["policyTypes"]
assert spec["ingress"] == [{"ports": [{"port": 8080, "protocol": "TCP"}]}], "API rule: %r" % spec["ingress"]
for name, ports in (("bifrost-database", [5432]), ("bifrost-redis", [6379])):
    rule = nps[name]["spec"]["ingress"][0]
    assert rule["from"] == [{"podSelector": {"matchLabels": server}}], "%s admits more than Bifrost: %r" % (name, rule)
    assert [p["port"] for p in rule["ports"]] == ports, "%s ports: %r" % (name, rule["ports"])' \
  "${NP_BUNDLED[@]}"
check_workload "networkPolicy: allowExternal false admits only ingressFrom to the API port" \
  "$NP"'
assert nps["bifrost"]["spec"]["ingress"][0]["from"] == [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "ingress-nginx"}}}], "ingressFrom not applied"' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false \
  --set-json 'networkPolicy.ingressFrom=[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"ingress-nginx"}}}]'
check_workload "networkPolicy: allowExternal false with no ingressFrom admits nobody, not everybody" \
  "$NP"'
assert "ingress" not in nps["bifrost"]["spec"], "an API rule rendered: %r" % nps["bifrost"]["spec"].get("ingress")' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[]'
# Kubernetes rejects a peer that names nothing, and an ipBlock together with a selector.
expect_render_failure "networkPolicy: schema rejects an empty ingressFrom peer" \
  "/networkPolicy/ingressFrom/0" \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{}]'
expect_render_failure "networkPolicy: schema rejects a null selector as a peer" \
  "/networkPolicy/ingressFrom/0" \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"podSelector":null}]'
expect_render_failure "networkPolicy: schema rejects an egress.to ipBlock without cidr" \
  "/networkPolicy/egress/to/0" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.to=[{"ipBlock":{}}]'
expect_render_failure "networkPolicy: schema rejects a malformed ipBlock cidr" \
  "/networkPolicy/ingressFrom/0/ipBlock/cidr" \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"ipBlock":{"cidr":"not-a-cidr"}}]'
expect_render_failure "networkPolicy: schema rejects a cidr with an out-of-range prefix" \
  "/networkPolicy/ingressFrom/0/ipBlock/cidr" \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"ipBlock":{"cidr":"10.0.0.0/33"}}]'
expect_render_failure "networkPolicy: schema rejects a malformed ipBlock except entry" \
  "/networkPolicy/egress/to/0/ipBlock/except/0" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true \
  --set-json 'networkPolicy.egress.to=[{"ipBlock":{"cidr":"10.0.0.0/8","except":["10.1.0.0"]}}]'
check_workload "networkPolicy: IPv4 and IPv6 ipBlocks with except are accepted" \
  "$NP"'
assert nps["bifrost"]["spec"]["ingress"][0]["from"] == [{"ipBlock": {"cidr": "10.0.0.0/8", "except": ["10.1.0.0/16"]}}, {"ipBlock": {"cidr": "2001:db8::/32"}}], "from: %r" % nps["bifrost"]["spec"]["ingress"][0].get("from")' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false \
  --set-json 'networkPolicy.ingressFrom=[{"ipBlock":{"cidr":"10.0.0.0/8","except":["10.1.0.0/16"]}},{"ipBlock":{"cidr":"2001:db8::/32"}}]'
check_workload "networkPolicy: IPv6 CIDRs with a dotted-decimal tail are accepted in cidr and except" \
  "$NP"'
assert nps["bifrost"]["spec"]["ingress"][0]["from"] == [{"ipBlock": {"cidr": "2001:db8::192.0.2.0/120", "except": ["2001:db8::192.0.2.128/121"]}}], "from: %r" % nps["bifrost"]["spec"]["ingress"][0].get("from")' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false \
  --set-json 'networkPolicy.ingressFrom=[{"ipBlock":{"cidr":"2001:db8::192.0.2.0/120","except":["2001:db8::192.0.2.128/121"]}}]'
expect_render_failure "networkPolicy: schema rejects a dotted-decimal IPv6 tail with an octet over 255" \
  "/networkPolicy/ingressFrom/0/ipBlock/cidr" \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"ipBlock":{"cidr":"2001:db8::192.0.2.256/120"}}]'
check_workload "networkPolicy: an empty selector is a valid peer (all pods in the namespace)" \
  "$NP"'
assert nps["bifrost"]["spec"]["ingress"][0]["from"] == [{"podSelector": {}}], "from: %r" % nps["bifrost"]["spec"]["ingress"][0].get("from")' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"podSelector":{}}]'
expect_render_failure "networkPolicy: schema rejects an egress.to peer with ipBlock and a selector" \
  "/networkPolicy/egress/to/0" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true \
  --set-json 'networkPolicy.egress.to=[{"ipBlock":{"cidr":"10.0.0.0/8"},"namespaceSelector":{}}]'
expect_render_failure "networkPolicy: ingressFrom while allowExternal is true fails instead of being ignored" \
  "networkPolicy.ingressFrom is set while networkPolicy.allowExternal is true" \
  --set networkPolicy.enabled=true \
  --set-json 'networkPolicy.ingressFrom=[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"ingress-nginx"}}}]'
expect_render_failure "networkPolicy: schema rejects an unknown key" \
  "additional properties 'ingressFromm' not allowed" \
  --set networkPolicy.enabled=true --set-json 'networkPolicy.ingressFromm=[]'
expect_render_failure "networkPolicy: schema rejects an unknown egress key" \
  "additional properties 'allowDNS' not allowed" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.allowDNS=true
check_workload "networkPolicy: egress allows DNS, egress.ports and the bundled stores" \
  "$NP"'
spec = nps["bifrost"]["spec"]
assert spec["policyTypes"] == ["Ingress", "Egress"], "egress not restricted"
assert egress_ports(nps["bifrost"]) == [53, 53, 443, 5432, 6379], "egress ports: %r" % egress_ports(nps["bifrost"])
stores = [r for r in spec["egress"] if "to" in r and r["to"] != OPENSHIFT_DNS]
assert all(r["to"][0]["podSelector"]["matchLabels"]["app.kubernetes.io/component"] in ("database", "redis") for r in stores), "bundled store egress not limited to the store pods"' \
  "${NP_BUNDLED[@]}" --set networkPolicy.egress.enabled=true
check_workload "networkPolicy: egress allows OpenShift's DNS pods on 5353, only in openshift-dns" \
  "$NP"'
rules = [r for r in nps["bifrost"]["spec"]["egress"] if r.get("to") == OPENSHIFT_DNS]
assert [sorted((p["port"], p["protocol"]) for p in r["ports"]) for r in rules] == [[(5353, "TCP"), (5353, "UDP")]], "OpenShift DNS rule: %r" % rules' \
  "${NP_BUNDLED[@]}" --set networkPolicy.egress.enabled=true
check_workload "networkPolicy: an empty egress.ports adds no rule that would allow every port" \
  "$NP"'
assert all(r.get("ports") for r in nps["bifrost"]["spec"]["egress"]), "an egress rule without ports allows all: %r" % nps["bifrost"]["spec"]["egress"]
assert egress_ports(nps["bifrost"]) == [53, 53, 5432, 6379], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  "${NP_BUNDLED[@]}" --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]'
check_workload "networkPolicy: external PostgreSQL and Redis ports are allowed to any destination" \
  "$NP"'
assert sorted(nps) == ["bifrost"], "store policies rendered for external stores: %r" % sorted(nps)
external = [r for r in nps["bifrost"]["spec"]["egress"] if "to" not in r and r["ports"][0]["port"] != 53]
assert [p["port"] for r in external for p in r["ports"]] == [443, 15432, 16379], "external ports: %r" % external' \
  "${NP_BUNDLED[@]}" --set networkPolicy.egress.enabled=true \
  --set postgresql.external.enabled=true --set postgresql.external.host=db.example.com --set postgresql.external.port=15432 \
  --set vectorStore.redis.external.enabled=true --set vectorStore.redis.external.host=redis.example.com --set vectorStore.redis.external.port=16379
check_workload "networkPolicy: ClickHouse logs store uses the native TLS port by default" \
  "$NP"'
assert 9440 in egress_ports(nps["bifrost"]), "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true \
  --set storage.logsStore.type=clickhouse --set storage.logsStore.clickhouse.host=ch.example.com --set storage.logsStore.clickhouse.secure=true
check_workload "networkPolicy: ClickHouse with an empty port allows the client's protocol default" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 9440], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set storage.logsStore.type=clickhouse --set storage.logsStore.clickhouse.host=ch.example.com --set storage.logsStore.clickhouse.secure=true \
  --set-json 'storage.logsStore.clickhouse.port=""'
check_workload "networkPolicy: Weaviate port comes only from a host:port suffix" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 80, 443], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate-0
check_workload "networkPolicy: Weaviate gRPC host without a port gets 443 when grpcSecured" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 443, 8080], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set vectorStore.weaviate.external.grpcHost=grpc.example.com --set vectorStore.weaviate.external.grpcSecured=true
check_workload "networkPolicy: Weaviate gRPC host without a port gets 80 when not secured, explicit ports kept" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 80, 8080], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set vectorStore.weaviate.external.grpcHost=grpc.example.com
check_workload "networkPolicy: Weaviate gRPC host with an explicit port keeps that port" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 8080, 50051], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set vectorStore.weaviate.external.grpcHost=grpc.example.com:50051 --set vectorStore.weaviate.external.grpcSecured=true
check_workload "networkPolicy: Weaviate gRPC bare IPv6 host gets grpc-go's default 443, not its last group" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 443, 8080], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="2001:db8::10"'
check_workload "networkPolicy: Weaviate gRPC bracketed IPv6 host with a port keeps that port" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 8080, 50051], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="[2001:db8::10]:50051"' --set vectorStore.weaviate.external.grpcSecured=true
check_workload "networkPolicy: Weaviate gRPC bracketed IPv6 host without a port gets 443" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 443, 8080], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="[2001:db8::10]"'
check_workload "networkPolicy: Weaviate gRPC target with a scheme keeps the endpoint's port" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 8080, 50051], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="dns:///weaviate.example.com:50051"'
check_workload "networkPolicy: Weaviate gRPC target with a scheme and no port gets 443 even when not secured" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 443, 8080], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="dns:///weaviate.example.com"'
check_workload "networkPolicy: Weaviate gRPC dns: target without slashes keeps the endpoint's port" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 8080, 50051], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set vectorStore.enabled=true --set vectorStore.type=weaviate \
  --set vectorStore.weaviate.external.enabled=true --set vectorStore.weaviate.external.host=weaviate.example.com:8080 \
  --set-json 'vectorStore.weaviate.external.grpcHost="dns:weaviate.example.com:50051"'
check_workload "networkPolicy: external pgvector database port is allowed" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 15433], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set storage.mode=sqlite --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set vectorStore.pgvector.external.enabled=true --set vectorStore.pgvector.external.host=vec.example.com \
  --set vectorStore.pgvector.external.port=15433 --set vectorStore.pgvector.external.user=vec \
  --set vectorStore.pgvector.external.database=vectors
check_workload "networkPolicy: external pgvector with an empty port allows the client's default 5432" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 5432], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set storage.mode=sqlite --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set vectorStore.pgvector.external.enabled=true --set vectorStore.pgvector.external.host=vec.example.com \
  --set-json 'vectorStore.pgvector.external.port=""' --set vectorStore.pgvector.external.user=vec \
  --set vectorStore.pgvector.external.database=vectors
check_workload "networkPolicy: pgvector on the external PostgreSQL allows its port when storage is not postgres" \
  "$NP"'
assert egress_ports(nps["bifrost"]) == [53, 53, 15432], "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set storage.mode=sqlite --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set postgresql.external.enabled=true --set postgresql.external.host=db.example.com --set postgresql.external.port=15432
check_workload "networkPolicy: pgvector on the bundled PostgreSQL reaches the database pod" \
  "$NP"'
stores = [r for r in nps["bifrost"]["spec"]["egress"] if "to" in r and r["to"] != OPENSHIFT_DNS]
assert [(r["to"][0]["podSelector"]["matchLabels"]["app.kubernetes.io/component"], [p["port"] for p in r["ports"]]) for r in stores] == [("database", [5432])], "store egress: %r" % stores' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[]' \
  --set storage.mode=postgres --set postgresql.enabled=true --set vectorStore.enabled=true --set vectorStore.type=pgvector
check_workload "networkPolicy: egress.ports accepts named ports, UDP and a numeric endPort range" \
  "$NP"'
rule = [r for r in nps["bifrost"]["spec"]["egress"] if any(p.get("port") == "https" for p in r["ports"])]
assert rule and rule[0]["ports"] == [{"port": "https", "protocol": "TCP"}, {"port": 4317, "protocol": "UDP"}, {"port": 30000, "endPort": 32767}], "ports: %r" % rule' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true \
  --set-json 'networkPolicy.egress.ports=[{"port":"https","protocol":"TCP"},{"port":4317,"protocol":"UDP"},{"port":30000,"endPort":32767}]'
expect_render_failure "networkPolicy: schema rejects egress port 0" \
  "/networkPolicy/egress/ports/0/port" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":0}]'
expect_render_failure "networkPolicy: schema rejects an unknown egress protocol" \
  "/networkPolicy/egress/ports/0/protocol" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":443,"protocol":"HTPS"}]'
expect_render_failure "networkPolicy: schema rejects endPort with a named port" \
  "/networkPolicy/egress/ports/0" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":"https","endPort":8443}]'
expect_render_failure "networkPolicy: template rejects endPort with a named port when the schema is skipped (as on Helm 3)" \
  "networkPolicy.egress.ports\[0\] sets endPort without a numeric port" --skip-schema-validation \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":"https","endPort":8443}]'
expect_render_failure "networkPolicy: template rejects endPort without a port when the schema is skipped (as on Helm 3)" \
  "networkPolicy.egress.ports\[0\] sets endPort without a numeric port" --skip-schema-validation \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"endPort":8443}]'
expect_render_failure "networkPolicy: rejects an endPort below port" \
  "networkPolicy.egress.ports\[1\] has endPort 443 below port 8443" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":443},{"port":8443,"endPort":443}]'
check_workload "networkPolicy: egress.ports accepts an endPort equal to port" \
  "$NP"'
rule = [r for r in nps["bifrost"]["spec"]["egress"] if any(p.get("endPort") for p in r["ports"])]
assert rule and rule[0]["ports"] == [{"port": 8443, "endPort": 8443}], "ports: %r" % rule' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"port":8443,"endPort":8443}]'
expect_render_failure "networkPolicy: schema rejects a misspelled egress port key" \
  "/networkPolicy/egress/ports/0" \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.ports=[{"prot":443}]'
check_workload "networkPolicy: cluster gossip and gRPC only between Bifrost pods" \
  "$NP"'
peers = [r for r in nps["bifrost"]["spec"]["ingress"] if "from" in r]
assert peers == [{"from": [{"podSelector": {"matchLabels": server}}], "ports": [{"port": 7946, "protocol": "TCP"}, {"port": 7946, "protocol": "UDP"}, {"port": 10102, "protocol": "TCP"}]}], "cluster rule: %r" % peers' \
  --set networkPolicy.enabled=true --set bifrost.cluster.enabled=true
check_workload "networkPolicy: broker cluster transport can reach the broker's port" \
  "$NP"'
assert 50051 in egress_ports(nps["bifrost"]), "egress ports: %r" % egress_ports(nps["bifrost"])' \
  --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set bifrost.cluster.enabled=true \
  --set bifrost.cluster.type=broker --set bifrost.cluster.broker.address=broker.example.com:50051
check_workload "networkPolicy: the A2A gRPC listener gets the API port's sources" \
  "$NP"'
api = [r for r in nps["bifrost"]["spec"]["ingress"] if any(p["port"] == 8080 for p in r["ports"])]
assert api == [{"ports": [{"port": 8080, "protocol": "TCP"}, {"port": 9095, "protocol": "TCP"}], "from": [{"podSelector": {"matchLabels": {"app": "gw"}}}]}], "API rule: %r" % api' \
  --set networkPolicy.enabled=true --set networkPolicy.allowExternal=false --set-json 'networkPolicy.ingressFrom=[{"podSelector":{"matchLabels":{"app":"gw"}}}]' \
  --set bifrost.server.a2aGrpcBaseDomain=a2a.example.com --set bifrost.server.a2aGrpcPort=9095

# pgvector renders its own Postgres connection: the external block when enabled,
# otherwise the chart's PostgreSQL, and refuses to render with neither.
echo ""
echo -e "${CYAN}🧭 Testing pgvector vector store...${NC}"
echo "---------------------------------------------------"
check_config "pgvector: falls back to the chart's PostgreSQL" \
  'vs = cfg["vector_store"]
assert vs["enabled"] is True and vs["type"] == "pgvector", "vector_store: %r" % vs
c = vs["config"]
assert c["host"].endswith("-postgresql") and c["port"] == "5432" and c["db_name"] == "bifrost", "config: %r" % c
assert c["user"] == "bifrost" and c["password"] == "testpass" and c["ssl_mode"] == "disable", "config: %r" % c' \
  --set storage.mode=postgres --set postgresql.enabled=true \
  --set postgresql.auth.password=testpass --set vectorStore.enabled=true --set vectorStore.type=pgvector
check_config "pgvector: the README fresh-install example renders on the bundled pgvector image" \
  'c = cfg["vector_store"]["config"]
assert c["host"].endswith("-postgresql") and c["db_name"] == "bifrost", "config: %r" % c' \
  --set storage.mode=postgres --set postgresql.enabled=true \
  --set postgresql.image.repository=pgvector/pgvector --set postgresql.image.tag=0.8.0-pg16 \
  --set vectorStore.enabled=true --set vectorStore.type=pgvector
check_config "pgvector: renders an external database with a secret password and pool settings" \
  'c = cfg["vector_store"]["config"]
assert c["host"] == "vec.db" and c["db_name"] == "vectors" and c["user"] == "vec" and c["ssl_mode"] == "require", "config: %r" % c
assert c["password"] == "env.BIFROST_PGVECTOR_PASSWORD", "password: %r" % c.get("password")
assert c["max_open_conns"] == 20 and c["statement_timeout"] == "30s", "pool: %r" % c' \
  --set storage.mode=sqlite --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set vectorStore.pgvector.external.enabled=true --set vectorStore.pgvector.external.host=vec.db \
  --set vectorStore.pgvector.external.user=vec --set vectorStore.pgvector.external.database=vectors \
  --set vectorStore.pgvector.external.existingSecret=vecsecret \
  --set vectorStore.pgvector.maxOpenConns=20 --set vectorStore.pgvector.statementTimeout=30s
check_config "pgvector: shares the external PostgreSQL's password command" \
  'c = cfg["vector_store"]["config"]
assert c["host"] == "pg.db" and c["password_command"] == {"command": "aws"} and "password" not in c, "config: %r" % c' \
  --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set postgresql.external.enabled=true --set postgresql.external.host=pg.db \
  --set postgresql.external.database=bifrost --set postgresql.external.sslMode=require \
  --set postgresql.external.passwordCommand.command=aws
# helm upgrade --reuse-values keeps the old release's values, which predate the
# vectorStore.pgvector block; enabling pgvector on such a release must still render.
check_config "pgvector: renders when vectorStore.pgvector is missing (helm upgrade --reuse-values)" \
  'c = cfg["vector_store"]["config"]
assert c["host"].endswith("-postgresql") and c["db_name"] == "bifrost", "config: %r" % c' \
  --set storage.mode=postgres --set postgresql.enabled=true \
  --set vectorStore.enabled=true --set vectorStore.type=pgvector --set vectorStore.pgvector=null
expect_render_failure "pgvector: refused with no PostgreSQL to connect to" "vectorStore.type pgvector needs a PostgreSQL database" \
  --set storage.mode=sqlite --set vectorStore.enabled=true --set vectorStore.type=pgvector
expect_render_failure "pgvector: refused when the external database has no host" "vectorStore.pgvector.external.host is required" \
  --set vectorStore.enabled=true --set vectorStore.type=pgvector \
  --set vectorStore.pgvector.external.enabled=true --set vectorStore.pgvector.external.user=u \
  --set vectorStore.pgvector.external.database=d

# License-check RBAC (rbac.licenseCheck.create). These are the chart's only
# cluster-scoped objects, so the tests pin both the switch and the exact grant.
echo ""
echo -e "${CYAN}🪪 Validating License-check RBAC Rendering...${NC}"
echo "----------------------------------------------"

# check_docs renders the chart and runs a Python assertion against every rendered
# document, available to the assertion as `docs`. `by_kind(kind)` returns the
# documents of one kind.
check_docs() {
  local test_name=$1
  local assertion=$2
  shift 2
  if ! helm template bifrost ./helm-charts/bifrost --set image.tag=v1.0.0 "$@" \
    > /tmp/helm-template-output.yaml 2>&1; then
    report_result "$test_name" 1
    echo -e "${YELLOW}  Error output:${NC}"
    head -10 /tmp/helm-template-output.yaml | sed 's/^/    /'
    return
  fi
  local reason
  reason=$(ASSERTION="$assertion" python3 -c '
import os, yaml
docs = [d for d in yaml.safe_load_all(open("/tmp/helm-template-output.yaml")) if d]
def by_kind(kind):
    return [d for d in docs if d.get("kind") == kind]
try:
    exec(os.environ["ASSERTION"])
except AssertionError as e:
    print(e or "assertion failed")
except Exception as e:
    print("%s: %s" % (type(e).__name__, e))
' 2>&1 || true)
  if [ -z "$reason" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}  $reason${NC}"
  fi
}

check_docs "licenseCheck: create=false renders no ClusterRole or ClusterRoleBinding" \
  'found = by_kind("ClusterRole") + by_kind("ClusterRoleBinding")
assert not found, "cluster-scoped RBAC rendered with create=false: %r" % [d["metadata"]["name"] for d in found]' \
  --set rbac.licenseCheck.create=false
check_docs "licenseCheck: default ClusterRole grants only get on kube-system and clusterversions/version" \
  'roles = by_kind("ClusterRole")
assert len(roles) == 1, "expected one ClusterRole, got %d" % len(roles)
assert roles[0]["rules"] == [
    {"apiGroups": [""], "resources": ["namespaces"], "resourceNames": ["kube-system"], "verbs": ["get"]},
    {"apiGroups": ["config.openshift.io"], "resources": ["clusterversions"], "resourceNames": ["version"], "verbs": ["get"]},
], "rules: %r" % roles[0]["rules"]'
check_docs "licenseCheck: ClusterRoleBinding binds the release ServiceAccount in the release namespace" \
  'role, bindings = by_kind("ClusterRole")[0], by_kind("ClusterRoleBinding")
assert len(bindings) == 1, "expected one ClusterRoleBinding, got %d" % len(bindings)
assert bindings[0]["subjects"] == [{"kind": "ServiceAccount", "name": "bifrost", "namespace": "bf-ns"}], "subjects: %r" % bindings[0]["subjects"]
assert bindings[0]["roleRef"] == {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": role["metadata"]["name"]}, "roleRef: %r" % bindings[0]["roleRef"]' \
  --namespace bf-ns
check_docs "licenseCheck: binding follows a custom serviceAccount.name" \
  'subjects = by_kind("ClusterRoleBinding")[0]["subjects"]
assert subjects == [{"kind": "ServiceAccount", "name": "gateway-sa", "namespace": "bf-ns"}], "subjects: %r" % subjects' \
  --namespace bf-ns --set serviceAccount.name=gateway-sa

# Cleanup
rm -f /tmp/helm-template-output.yaml

# Final Summary
echo ""
echo "======================================"
echo "🏁 Helm Template Validation Complete!"
echo "======================================"
echo -e "${GREEN}Passed: $TESTS_PASSED${NC}"
echo -e "${RED}Failed: $TESTS_FAILED${NC}"
echo ""

if [ "$TESTS_FAILED" -gt 0 ]; then
  echo -e "${RED}❌ Some template validations failed. Please review the output above.${NC}"
  exit 1
else
  echo -e "${GREEN}✅ All template validations passed successfully!${NC}"
  exit 0
fi
