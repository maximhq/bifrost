#!/usr/bin/env bash
set -euo pipefail

# Helm config.json field validation script for Bifrost
# Validates that all fields from config.schema.json are properly rendered
# in the helm template output config.json

echo "🔍 Validating Helm Config JSON Fields (config.schema.json coverage)..."
echo "======================================================================"

# Color codes
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
NC='\033[0m'

TESTS_PASSED=0
TESTS_FAILED=0
TMPDIR=$(mktemp -d)
trap "rm -rf $TMPDIR" EXIT

CHART_DIR="./helm-charts/bifrost"

report_result() {
  local test_name=$1
  local result=$2

  if [ "$result" -eq 0 ]; then
    echo -e "${GREEN}  ✅ $test_name${NC}"
    TESTS_PASSED=$((TESTS_PASSED + 1))
  else
    echo -e "${RED}  ❌ $test_name${NC}"
    TESTS_FAILED=$((TESTS_FAILED + 1))
  fi
}

# Render template and extract config.json into $TMPDIR/config.json
# Usage: render_config <values-file>
render_config() {
  local values_file=$1
  if ! helm template bifrost "$CHART_DIR" \
       --set image.tag=v1.0.0 \
       -f "$values_file" \
       > "$TMPDIR/rendered.yaml" 2>"$TMPDIR/render-err.txt"; then
    echo -e "${RED}    Render failed:${NC}"
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
    return 1
  fi

  # Extract config.json value from ConfigMap
  python3 -c "
import yaml, json, sys
docs = list(yaml.safe_load_all(open('$TMPDIR/rendered.yaml')))
for doc in docs:
    if doc and doc.get('kind') == 'ConfigMap' and 'config.json' in doc.get('data', {}):
        cfg = json.loads(doc['data']['config.json'])
        json.dump(cfg, open('$TMPDIR/config.json', 'w'), indent=2)
        sys.exit(0)
print('ERROR: config.json not found in rendered ConfigMap', file=sys.stderr)
sys.exit(1)
" 2>"$TMPDIR/extract-err.txt"
}

# Assert a JSON path exists (is not null/missing) in config.json
# Usage: assert_field "test name" ".path.to.field"
assert_field() {
  local test_name=$1
  local jq_path=$2
  local result
  result=$(python3 -c "
import json, sys
cfg = json.load(open('$TMPDIR/config.json'))
parts = '$jq_path'.strip('.').split('.')
obj = cfg
for p in parts:
    if p.startswith('[') and p.endswith(']'):
        idx = int(p[1:-1])
        if not isinstance(obj, list) or idx >= len(obj):
            print('MISSING')
            sys.exit(0)
        obj = obj[idx]
    elif isinstance(obj, dict) and p in obj:
        obj = obj[p]
    else:
        print('MISSING')
        sys.exit(0)
print('FOUND')
" 2>/dev/null)
  if [ "$result" = "FOUND" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}    Expected field '$jq_path' in config.json${NC}"
  fi
}

# Assert a JSON path equals a specific value
# Usage: assert_field_value "test name" ".path.to.field" "expected_value"
assert_field_value() {
  local test_name=$1
  local jq_path=$2
  local expected=$3
  local result
  result=$(python3 -c "
import json, sys
cfg = json.load(open('$TMPDIR/config.json'))
parts = '$jq_path'.strip('.').split('.')
obj = cfg
for p in parts:
    if p.startswith('[') and p.endswith(']'):
        idx = int(p[1:-1])
        if not isinstance(obj, list) or idx >= len(obj):
            print('MISSING')
            sys.exit(0)
        obj = obj[idx]
    elif isinstance(obj, dict) and p in obj:
        obj = obj[p]
    else:
        print('MISSING')
        sys.exit(0)
print(json.dumps(obj))
" 2>/dev/null)
  local expected_json
  expected_json=$(python3 -c "
import json
raw = '''$expected'''
if raw == 'true': print('true')
elif raw == 'false': print('false')
elif raw == 'null': print('null')
else: print(json.dumps($expected))
" 2>/dev/null || echo "\"$expected\"")
  if [ "$result" = "$expected_json" ]; then
    report_result "$test_name" 0
  else
    report_result "$test_name" 1
    echo -e "${YELLOW}    Expected '$jq_path' = $expected_json, got: $result${NC}"
  fi
}

###############################################################################
# 1. Schema + Encryption Key + Client Config
###############################################################################
echo ""
echo -e "${CYAN}📋 1/10 - Schema, Encryption Key & Client Config${NC}"
echo "---------------------------------------------------"

cat > "$TMPDIR/values-client.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  encryptionKey: "my-secret-passphrase"
  client:
    dropExcessRequests: true
    initialPoolSize: 500
    allowedOrigins:
      - "https://example.com"
    enableLogging: true
    disableContentLogging: true
    disableDbPingsInHealth: true
    disableBifrostUserAgent: true
    logRetentionDays: 30
    enforceGovernanceHeader: true
    maxRequestBodySizeMb: 50
    compat:
      convertTextToChat: true
      convertChatToResponses: true
      shouldDropParams: true
      shouldConvertParams: true
    prometheusLabels:
      - "team"
      - "env"
    headerFilterConfig:
      allowlist:
        - "x-custom-header"
      denylist:
        - "x-blocked"
    asyncJobResultTTL: 300
    requiredHeaders:
      - "X-Request-ID"
    loggingHeaders:
      - "X-Trace-ID"
    allowedHeaders:
      - "Authorization"
    mcpAgentDepth: 5
    mcpToolExecutionTimeout: 30
    mcpCodeModeBindingLevel: "server"
    mcpToolSyncInterval: 60
    hideDeletedVirtualKeysInFilters: true
    mcpClientMetadataUrl: "https://public.example.com/bifrost/client.json"
VALS

render_config "$TMPDIR/values-client.yaml"
assert_field_value 'schema field' '.$schema' '"https://www.getbifrost.ai/schema"'
assert_field_value 'encryption_key' '.encryption_key' '"my-secret-passphrase"'
assert_field_value 'client.drop_excess_requests' '.client.drop_excess_requests' 'true'
assert_field_value 'client.initial_pool_size' '.client.initial_pool_size' '500'
assert_field 'client.allowed_origins' '.client.allowed_origins'
assert_field_value 'client.enable_logging' '.client.enable_logging' 'true'
assert_field_value 'client.disable_content_logging' '.client.disable_content_logging' 'true'
assert_field_value 'client.disable_db_pings_in_health' '.client.disable_db_pings_in_health' 'true'
assert_field_value 'client.disable_bifrost_user_agent' '.client.disable_bifrost_user_agent' 'true'
assert_field_value 'client.log_retention_days' '.client.log_retention_days' '30'
assert_field_value 'client.enforce_governance_header' '.client.enforce_governance_header' 'true'
assert_field_value 'client.max_request_body_size_mb' '.client.max_request_body_size_mb' '50'
assert_field_value 'client.compat.convert_text_to_chat' '.client.compat.convert_text_to_chat' 'true'
assert_field_value 'client.compat.convert_chat_to_responses' '.client.compat.convert_chat_to_responses' 'true'
assert_field_value 'client.compat.should_drop_params' '.client.compat.should_drop_params' 'true'
assert_field_value 'client.compat.should_convert_params' '.client.compat.should_convert_params' 'true'
assert_field 'client.prometheus_labels' '.client.prometheus_labels'
assert_field 'client.header_filter_config.allowlist' '.client.header_filter_config.allowlist'
assert_field 'client.header_filter_config.denylist' '.client.header_filter_config.denylist'

# Gap 1+2: New client properties
assert_field_value 'client.async_job_result_ttl' '.client.async_job_result_ttl' '300'
assert_field 'client.required_headers' '.client.required_headers'
assert_field 'client.logging_headers' '.client.logging_headers'
assert_field 'client.allowed_headers' '.client.allowed_headers'
assert_field_value 'client.mcp_agent_depth' '.client.mcp_agent_depth' '5'
assert_field_value 'client.mcp_tool_execution_timeout' '.client.mcp_tool_execution_timeout' '30'
assert_field_value 'client.mcp_code_mode_binding_level' '.client.mcp_code_mode_binding_level' '"server"'
assert_field_value 'client.mcp_tool_sync_interval' '.client.mcp_tool_sync_interval' '60'
assert_field_value 'client.hide_deleted_virtual_keys_in_filters' '.client.hide_deleted_virtual_keys_in_filters' 'true'
assert_field_value 'client.mcp_client_metadata_url' '.client.mcp_client_metadata_url' '"https://public.example.com/bifrost/client.json"'

###############################################################################
# 1b. Server Config
###############################################################################
echo ""
echo -e "${CYAN}🖥️  1b - Server Config${NC}"
echo "----------------------"

cat > "$TMPDIR/values-server.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  server:
    readBufferSize: 131072
VALS

render_config "$TMPDIR/values-server.yaml"
assert_field_value 'server.read_buffer_size' '.server.read_buffer_size' '131072'

###############################################################################
# 2. Framework (Pricing)
###############################################################################
echo ""
echo -e "${CYAN}💰 2/10 - Framework Config (Pricing)${NC}"
echo "--------------------------------------"

cat > "$TMPDIR/values-framework.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  framework:
    pricing:
      pricingUrl: "https://custom-pricing.example.com/data.json"
      pricingSyncInterval: 7200
VALS

render_config "$TMPDIR/values-framework.yaml"
assert_field_value 'framework.pricing.pricing_url' '.framework.pricing.pricing_url' '"https://custom-pricing.example.com/data.json"'
assert_field_value 'framework.pricing.pricing_sync_interval' '.framework.pricing.pricing_sync_interval' '7200'

###############################################################################
# 3. Providers (standard, azure, vertex, bedrock, network/concurrency/proxy)
###############################################################################
echo ""
echo -e "${CYAN}🔑 3/10 - Provider Configurations${NC}"
echo "-----------------------------------"

cat > "$TMPDIR/values-providers.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  providers:
    openai:
      keys:
        - name: "primary-key"
          value: "sk-test"
          weight: 1
          models:
            - "gpt-4o"
            - "gpt-4o-mini"
          use_for_batch_api: true
      network_config:
        base_url: "https://custom.openai.com"
        extra_headers:
          X-Custom: "value"
        default_request_timeout_in_seconds: 120
        max_retries: 5
        retry_backoff_initial_ms: 200
        retry_backoff_max_ms: 10000
      concurrency_and_buffer_size:
        concurrency: 50
        buffer_size: 100
      proxy_config:
        type: "http"
        url: "http://proxy:3128"
        username: "user"
        password: "pass"
        ca_cert_pem: "PEM_DATA"
      send_back_raw_response: true
    azure:
      keys:
        - name: "azure-key"
          value: "az-test"
          weight: 1
          azure_key_config:
            endpoint: "https://myresource.openai.azure.com"
            api_version: "2024-02-15-preview"
    vertex:
      keys:
        - name: "vertex-key"
          value: ""
          weight: 1
          vertex_key_config:
            project_id: "my-project"
            region: "us-central1"
            auth_credentials: "env.GOOGLE_CREDS"
    bedrock:
      keys:
        - name: "bedrock-key"
          value: ""
          weight: 1
          bedrock_key_config:
            region: "us-east-1"
            access_key: "env.AWS_KEY"
            secret_key: "env.AWS_SECRET"
            session_token: "env.AWS_TOKEN"
            arn: "arn:aws:iam::role/test"
VALS

render_config "$TMPDIR/values-providers.yaml"

# Standard provider keys
assert_field_value 'providers.openai.keys[0].name' '.providers.openai.keys.[0].name' '"primary-key"'
assert_field_value 'providers.openai.keys[0].value' '.providers.openai.keys.[0].value' '"sk-test"'
assert_field_value 'providers.openai.keys[0].weight' '.providers.openai.keys.[0].weight' '1'
assert_field 'providers.openai.keys[0].models' '.providers.openai.keys.[0].models'
assert_field_value 'providers.openai.keys[0].use_for_batch_api' '.providers.openai.keys.[0].use_for_batch_api' 'true'

# Network config
assert_field_value 'providers.openai.network_config.base_url' '.providers.openai.network_config.base_url' '"https://custom.openai.com"'
assert_field 'providers.openai.network_config.extra_headers' '.providers.openai.network_config.extra_headers'
assert_field_value 'providers.openai.network_config.default_request_timeout_in_seconds' '.providers.openai.network_config.default_request_timeout_in_seconds' '120'
assert_field_value 'providers.openai.network_config.max_retries' '.providers.openai.network_config.max_retries' '5'
assert_field_value 'providers.openai.network_config.retry_backoff_initial' '.providers.openai.network_config.retry_backoff_initial' '200'
assert_field_value 'providers.openai.network_config.retry_backoff_max' '.providers.openai.network_config.retry_backoff_max' '10000'

# Concurrency config
assert_field_value 'providers.openai.concurrency_and_buffer_size.concurrency' '.providers.openai.concurrency_and_buffer_size.concurrency' '50'
assert_field_value 'providers.openai.concurrency_and_buffer_size.buffer_size' '.providers.openai.concurrency_and_buffer_size.buffer_size' '100'

# Proxy config
assert_field_value 'providers.openai.proxy_config.type' '.providers.openai.proxy_config.type' '"http"'
assert_field_value 'providers.openai.proxy_config.url' '.providers.openai.proxy_config.url' '"http://proxy:3128"'
assert_field_value 'providers.openai.proxy_config.username' '.providers.openai.proxy_config.username' '"user"'
assert_field_value 'providers.openai.proxy_config.password' '.providers.openai.proxy_config.password' '"pass"'
assert_field_value 'providers.openai.proxy_config.ca_cert_pem' '.providers.openai.proxy_config.ca_cert_pem' '"PEM_DATA"'

# send_back_raw_response
assert_field_value 'providers.openai.send_back_raw_response' '.providers.openai.send_back_raw_response' 'true'

# Azure key config
assert_field_value 'providers.azure.keys[0].azure_key_config.endpoint' '.providers.azure.keys.[0].azure_key_config.endpoint' '"https://myresource.openai.azure.com"'
assert_field_value 'providers.azure.keys[0].azure_key_config.api_version' '.providers.azure.keys.[0].azure_key_config.api_version' '"2024-02-15-preview"'

# Vertex key config
assert_field_value 'providers.vertex.keys[0].vertex_key_config.project_id' '.providers.vertex.keys.[0].vertex_key_config.project_id' '"my-project"'
assert_field_value 'providers.vertex.keys[0].vertex_key_config.region' '.providers.vertex.keys.[0].vertex_key_config.region' '"us-central1"'
assert_field_value 'providers.vertex.keys[0].vertex_key_config.auth_credentials' '.providers.vertex.keys.[0].vertex_key_config.auth_credentials' '"env.GOOGLE_CREDS"'

# Bedrock key config
assert_field_value 'providers.bedrock.keys[0].bedrock_key_config.region' '.providers.bedrock.keys.[0].bedrock_key_config.region' '"us-east-1"'
assert_field_value 'providers.bedrock.keys[0].bedrock_key_config.access_key' '.providers.bedrock.keys.[0].bedrock_key_config.access_key' '"env.AWS_KEY"'
assert_field_value 'providers.bedrock.keys[0].bedrock_key_config.secret_key' '.providers.bedrock.keys.[0].bedrock_key_config.secret_key' '"env.AWS_SECRET"'
assert_field_value 'providers.bedrock.keys[0].bedrock_key_config.session_token' '.providers.bedrock.keys.[0].bedrock_key_config.session_token' '"env.AWS_TOKEN"'
assert_field_value 'providers.bedrock.keys[0].bedrock_key_config.arn' '.providers.bedrock.keys.[0].bedrock_key_config.arn' '"arn:aws:iam::role/test"'

###############################################################################
# 4. Governance (budgets, rate_limits, customers, teams, virtual_keys, auth_config) and model routers
###############################################################################
echo ""
echo -e "${CYAN}🏛️  4/10 - Governance Configuration${NC}"
echo "-------------------------------------"

cat > "$TMPDIR/values-governance.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  governance:
    budgets:
      - id: "budget-1"
        max_limit: 100
        reset_duration: "1M"
      - id: "budget-vk-1"
        max_limit: 50
        reset_duration: "1M"
        virtual_key_id: "vk-1"
    rateLimits:
      - id: "rl-1"
        token_max_limit: 50000
        token_reset_duration: "1d"
        request_max_limit: 1000
        request_reset_duration: "1h"
    customers:
      - id: "cust-1"
        name: "Acme Corp"
        budget_id: "budget-1"
        rate_limit_id: "rl-1"
    teams:
      - id: "team-1"
        name: "Engineering"
        customer_id: "cust-1"
        budget_id: "budget-1"
        rate_limit_id: "rl-1"
        profile:
          department: "eng"
        config:
          max_tokens: 4096
        claims:
          role: "admin"
    virtualKeys:
      - id: "vk-1"
        name: "Test VK"
        value: "vk-test-value"
        description: "A test virtual key"
        is_active: true
        team_id: "team-1"
        rate_limit_id: "rl-1"
        provider_configs:
          - provider: "openai"
            weight: 1.0
            allowed_models:
              - "gpt-4o"
            rate_limit_id: "rl-1"
            keys:
              - key_id: "key-uuid-1"
                name: "vk-provider-key"
                value: "sk-test"
        mcp_configs:
          - mcp_client_id: 1
            tools_to_execute:
              - "search"
              - "compute"
      - id: "vk-2"
        name: "Customer VK"
        value: "vk-customer-value"
        customer_id: "cust-1"
    modelConfigs:
      - id: "mc-1"
        model_name: "gpt-4o"
        provider: "openai"
        budget_id: "budget-1"
        rate_limit_id: "rl-1"
    providers:
      - name: "openai"
        budget_id: "budget-1"
        rate_limit_id: "rl-1"
        send_back_raw_request: false
        send_back_raw_response: false
    authConfig:
      adminUsername: "admin"
      adminPassword: "secret"
      isEnabled: true
      disableAuthOnInference: true
VALS

render_config "$TMPDIR/values-governance.yaml"

# Budgets
assert_field_value 'governance.budgets[0].id' '.governance.budgets.[0].id' '"budget-1"'
assert_field_value 'governance.budgets[0].max_limit' '.governance.budgets.[0].max_limit' '100'
assert_field_value 'governance.budgets[0].reset_duration' '.governance.budgets.[0].reset_duration' '"1M"'
assert_field_value 'governance.budgets[1].id' '.governance.budgets.[1].id' '"budget-vk-1"'
assert_field_value 'governance.budgets[1].virtual_key_id' '.governance.budgets.[1].virtual_key_id' '"vk-1"'

# Rate limits
assert_field_value 'governance.rate_limits[0].id' '.governance.rate_limits.[0].id' '"rl-1"'
assert_field_value 'governance.rate_limits[0].token_max_limit' '.governance.rate_limits.[0].token_max_limit' '50000'
assert_field_value 'governance.rate_limits[0].token_reset_duration' '.governance.rate_limits.[0].token_reset_duration' '"1d"'
assert_field_value 'governance.rate_limits[0].request_max_limit' '.governance.rate_limits.[0].request_max_limit' '1000'
assert_field_value 'governance.rate_limits[0].request_reset_duration' '.governance.rate_limits.[0].request_reset_duration' '"1h"'

# Customers
assert_field_value 'governance.customers[0].id' '.governance.customers.[0].id' '"cust-1"'
assert_field_value 'governance.customers[0].name' '.governance.customers.[0].name' '"Acme Corp"'
assert_field_value 'governance.customers[0].budget_id' '.governance.customers.[0].budget_id' '"budget-1"'
assert_field_value 'governance.customers[0].rate_limit_id' '.governance.customers.[0].rate_limit_id' '"rl-1"'

# Teams
assert_field_value 'governance.teams[0].id' '.governance.teams.[0].id' '"team-1"'
assert_field_value 'governance.teams[0].name' '.governance.teams.[0].name' '"Engineering"'
assert_field_value 'governance.teams[0].customer_id' '.governance.teams.[0].customer_id' '"cust-1"'
assert_field_value 'governance.teams[0].budget_id' '.governance.teams.[0].budget_id' '"budget-1"'
assert_field_value 'governance.teams[0].rate_limit_id' '.governance.teams.[0].rate_limit_id' '"rl-1"'
assert_field 'governance.teams[0].profile' '.governance.teams.[0].profile'
assert_field 'governance.teams[0].config' '.governance.teams.[0].config'
assert_field 'governance.teams[0].claims' '.governance.teams.[0].claims'

# Virtual keys
assert_field_value 'governance.virtual_keys[0].id' '.governance.virtual_keys.[0].id' '"vk-1"'
assert_field_value 'governance.virtual_keys[0].name' '.governance.virtual_keys.[0].name' '"Test VK"'
assert_field_value 'governance.virtual_keys[0].value' '.governance.virtual_keys.[0].value' '"vk-test-value"'
assert_field_value 'governance.virtual_keys[0].description' '.governance.virtual_keys.[0].description' '"A test virtual key"'
assert_field_value 'governance.virtual_keys[0].is_active' '.governance.virtual_keys.[0].is_active' 'true'
assert_field_value 'governance.virtual_keys[0].team_id' '.governance.virtual_keys.[0].team_id' '"team-1"'
assert_field_value 'governance.virtual_keys[1].customer_id' '.governance.virtual_keys.[1].customer_id' '"cust-1"'
assert_field_value 'governance.virtual_keys[0].rate_limit_id' '.governance.virtual_keys.[0].rate_limit_id' '"rl-1"'
assert_field 'governance.virtual_keys[0].provider_configs' '.governance.virtual_keys.[0].provider_configs'
assert_field_value 'governance.virtual_keys[0].provider_configs[0].provider' '.governance.virtual_keys.[0].provider_configs.[0].provider' '"openai"'
assert_field 'governance.virtual_keys[0].provider_configs[0].allowed_models' '.governance.virtual_keys.[0].provider_configs.[0].allowed_models'
assert_field 'governance.virtual_keys[0].provider_configs[0].keys' '.governance.virtual_keys.[0].provider_configs.[0].keys'
assert_field 'governance.virtual_keys[0].mcp_configs' '.governance.virtual_keys.[0].mcp_configs'
assert_field_value 'governance.virtual_keys[0].mcp_configs[0].mcp_client_id' '.governance.virtual_keys.[0].mcp_configs.[0].mcp_client_id' '1'
assert_field 'governance.virtual_keys[0].mcp_configs[0].tools_to_execute' '.governance.virtual_keys.[0].mcp_configs.[0].tools_to_execute'

# Model configs (Gap 5a)
assert_field 'governance.model_configs' '.governance.model_configs'
assert_field_value 'governance.model_configs[0].id' '.governance.model_configs.[0].id' '"mc-1"'
assert_field_value 'governance.model_configs[0].model_name' '.governance.model_configs.[0].model_name' '"gpt-4o"'
assert_field_value 'governance.model_configs[0].provider' '.governance.model_configs.[0].provider' '"openai"'
assert_field_value 'governance.model_configs[0].budget_id' '.governance.model_configs.[0].budget_id' '"budget-1"'
assert_field_value 'governance.model_configs[0].rate_limit_id' '.governance.model_configs.[0].rate_limit_id' '"rl-1"'

# Providers (Gap 5b)
assert_field 'governance.providers' '.governance.providers'
assert_field_value 'governance.providers[0].name' '.governance.providers.[0].name' '"openai"'
assert_field_value 'governance.providers[0].budget_id' '.governance.providers.[0].budget_id' '"budget-1"'
assert_field_value 'governance.providers[0].rate_limit_id' '.governance.providers.[0].rate_limit_id' '"rl-1"'

# Auth config
assert_field_value 'governance.auth_config.admin_username' '.governance.auth_config.admin_username' '"admin"'
assert_field_value 'governance.auth_config.admin_password' '.governance.auth_config.admin_password' '"secret"'
assert_field_value 'governance.auth_config.is_enabled' '.governance.auth_config.is_enabled' 'true'

# Model routers render verbatim as top-level model_routers: a classifier router with a tier target
# that pins a key by name and carries its own fallbacks, and a conditional router whose target
# carries its own fallbacks, with chained, team-scoped routing.
cat > "$TMPDIR/values-model-routers.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  modelRouters:
    - id: "support"
      name: "Support"
      description: "Classifies support traffic"
      mode: "classifier"
      classifier: "decision"
      decision:
        provider: "typesafe"
        model: "jev-latest"
      keywords:
        simple_keywords: ["reset my password"]
        medium_keywords: ["invoice question"]
        complex_keywords: ["SSO migration"]
      targets:
        - tier: "COMPLEX"
          provider: "anthropic"
          model: "claude-sonnet-4-5"
          provider_key_name: "anthropic-main"
          weight: 1
          ttft_timeout_ms: 5000
          fallbacks:
            - "openai/gpt-4o"
            - provider: "azure"
              model: "gpt-4o"
              provider_key_name: "azure-eu"
      routing:
        enabled: true
        scope: "global"
        priority: 3
        empty_target: "next_router"
    - id: "gpt-to-azure"
      name: "GPT to Azure"
      mode: "conditional"
      targets:
        - provider: "azure"
          key_id: "key-azure-1"
          weight: 1
          fallbacks:
            - "anthropic/claude-sonnet-4-5"
            - provider: "openai"
              model: "gpt-4o"
              provider_key_name: "openai-eu"
      routing:
        cel_expression: "model.startsWith('gpt-')"
        scope: "team"
        scope_id: "team-1"
        priority: 0
        chain: true
VALS

render_config "$TMPDIR/values-model-routers.yaml"
assert_field_value 'model_routers[0].id' '.model_routers.[0].id' '"support"'
assert_field_value 'model_routers[0].description' '.model_routers.[0].description' '"Classifies support traffic"'
assert_field_value 'model_routers[0].mode' '.model_routers.[0].mode' '"classifier"'
assert_field_value 'model_routers[0].classifier' '.model_routers.[0].classifier' '"decision"'
assert_field_value 'model_routers[0].decision.model' '.model_routers.[0].decision.model' '"jev-latest"'
assert_field_value 'model_routers[0].keywords.complex_keywords' '.model_routers.[0].keywords.complex_keywords' '["SSO migration"]'
assert_field_value 'model_routers[0].targets[0].tier' '.model_routers.[0].targets.[0].tier' '"COMPLEX"'
assert_field_value 'model_routers[0].targets[0].provider_key_name' '.model_routers.[0].targets.[0].provider_key_name' '"anthropic-main"'
assert_field_value 'model_routers[0].targets[0].weight' '.model_routers.[0].targets.[0].weight' '1'
assert_field_value 'model_routers[0].targets[0].ttft_timeout_ms' '.model_routers.[0].targets.[0].ttft_timeout_ms' '5000'
assert_field_value 'model_routers[0].targets[0].fallbacks[0] (string)' '.model_routers.[0].targets.[0].fallbacks.[0]' '"openai/gpt-4o"'
assert_field_value 'model_routers[0].targets[0].fallbacks[1].provider_key_name (object)' '.model_routers.[0].targets.[0].fallbacks.[1].provider_key_name' '"azure-eu"'
assert_field_value 'model_routers[0].routing.enabled' '.model_routers.[0].routing.enabled' 'true'
assert_field_value 'model_routers[0].routing.scope' '.model_routers.[0].routing.scope' '"global"'
assert_field_value 'model_routers[0].routing.priority' '.model_routers.[0].routing.priority' '3'
assert_field_value 'model_routers[0].routing.empty_target' '.model_routers.[0].routing.empty_target' '"next_router"'
assert_field_value 'model_routers[1].mode' '.model_routers.[1].mode' '"conditional"'
assert_field_value 'model_routers[1].targets[0].provider' '.model_routers.[1].targets.[0].provider' '"azure"'
assert_field_value 'model_routers[1].targets[0].key_id' '.model_routers.[1].targets.[0].key_id' '"key-azure-1"'
assert_field_value 'model_routers[1].targets[0].fallbacks[0] (string)' '.model_routers.[1].targets.[0].fallbacks.[0]' '"anthropic/claude-sonnet-4-5"'
assert_field_value 'model_routers[1].targets[0].fallbacks[1].provider_key_name (object)' '.model_routers.[1].targets.[0].fallbacks.[1].provider_key_name' '"openai-eu"'
assert_field_value 'model_routers[1].routing.cel_expression' '.model_routers.[1].routing.cel_expression' '"model.startsWith('\''gpt-'\'')"'
assert_field_value 'model_routers[1].routing.scope' '.model_routers.[1].routing.scope' '"team"'
assert_field_value 'model_routers[1].routing.scope_id' '.model_routers.[1].routing.scope_id' '"team-1"'
assert_field_value 'model_routers[1].routing.priority' '.model_routers.[1].routing.priority' '0'
assert_field_value 'model_routers[1].routing.chain' '.model_routers.[1].routing.chain' 'true'

###############################################################################
# 5. Top-level Auth Config
###############################################################################
echo ""
echo -e "${CYAN}🔐 5/10 - Top-level Auth Config${NC}"
echo "--------------------------------"

cat > "$TMPDIR/values-auth.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  authConfig:
    adminUsername: "root"
    adminPassword: "rootpass"
    isEnabled: true
    disableAuthOnInference: false
VALS

render_config "$TMPDIR/values-auth.yaml"
assert_field_value 'auth_config.admin_username' '.auth_config.admin_username' '"root"'
assert_field_value 'auth_config.admin_password' '.auth_config.admin_password' '"rootpass"'
assert_field_value 'auth_config.is_enabled' '.auth_config.is_enabled' 'true'

###############################################################################
# 6. Plugins (telemetry, logging, governance, maxim, semantic_cache, otel, datadog, custom)
###############################################################################
echo ""
echo -e "${CYAN}🔌 6/10 - Plugins Configuration${NC}"
echo "--------------------------------"

cat > "$TMPDIR/values-plugins.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  plugins:
    telemetry:
      enabled: true
      config:
        push_gateway:
          enabled: true
          push_gateway_url: "http://pushgateway:9091"
          job_name: "bifrost-test"
          instance_id: "node-1"
          push_interval: 30
          basic_auth:
            username: "prom"
            password: "prompass"
    logging:
      enabled: true
      config: {}
    governance:
      enabled: true
      config:
        is_vk_mandatory: true
        required_headers:
          - "X-Team-ID"
        is_enterprise: true
    maxim:
      enabled: true
      config:
        api_key: "maxim-key-123"
        log_repo_id: "repo-456"
      secretRef:
        name: ""
        key: "api-key"
    semanticCache:
      enabled: true
      config:
        provider: "openai"
        embedding_model: "text-embedding-3-small"
        dimension: 1536
        threshold: 0.85
        ttl: "10m"
        conversation_history_threshold: 5
        cache_by_model: true
        cache_by_provider: false
        exclude_system_prompt: true
        vector_store_namespace: "bifrost-cache"
    otel:
      enabled: true
      config:
        service_name: "bifrost-test"
        collector_url: "otel-collector:4317"
        trace_type: "genai_extension"
        protocol: "grpc"
        metrics_enabled: true
        metrics_endpoint: "otel-collector:4317"
        metrics_push_interval: 30
        headers:
          Authorization: "Bearer token"
        tls_ca_cert: "/certs/ca.pem"
        insecure: true
    datadog:
      enabled: true
      config:
        service_name: "bifrost-dd"
        ml_app: "bifrost-ml"
        agent_addr: "dd-agent:8126"
        dogstatsd_addr: "dd-agent:8125"
        env: "staging"
        version: "1.0.0"
        custom_tags:
          team: "platform"
        enable_metrics: true
        enable_traces: true
        enable_llm_obs: true
        disable_content_logging: false
        agentless: true
        api_key: "env.DD_API_KEY"
        site: "datadoghq.com"
        request_headers:
          - "x-bf-session-id"
    custom:
      - name: "my-plugin"
        enabled: true
        path: "/plugins/my-plugin.so"
        version: 2
        config:
          key1: "val1"
vectorStore:
  enabled: true
  type: weaviate
  weaviate:
    enabled: true
VALS

render_config "$TMPDIR/values-plugins.yaml"

# Telemetry plugin
assert_field_value 'plugins: telemetry name' '.plugins.[0].name' '"telemetry"'
assert_field_value 'plugins: telemetry enabled' '.plugins.[0].enabled' 'true'
assert_field 'plugins: telemetry push_gateway' '.plugins.[0].config.push_gateway'

# Logging plugin
assert_field_value 'plugins: logging name' '.plugins.[1].name' '"logging"'

# Governance plugin
assert_field_value 'plugins: governance name' '.plugins.[2].name' '"governance"'
if python3 -c "import json, sys; sys.exit(0 if 'is_vk_mandatory' not in json.load(open('$TMPDIR/config.json'))['plugins'][2]['config'] else 1)"; then
  report_result 'plugins: governance is_vk_mandatory not rendered (deprecated)' 0
else
  report_result 'plugins: governance is_vk_mandatory not rendered (deprecated)' 1
  echo -e "${YELLOW}    the governance plugin config carries is_vk_mandatory, which the plugin ignores${NC}"
fi
assert_field 'plugins: governance required_headers' '.plugins.[2].config.required_headers'
assert_field_value 'plugins: governance is_enterprise' '.plugins.[2].config.is_enterprise' 'true'

# Maxim plugin
assert_field_value 'plugins: maxim name' '.plugins.[3].name' '"maxim"'
assert_field_value 'plugins: maxim api_key' '.plugins.[3].config.api_key' '"maxim-key-123"'
assert_field_value 'plugins: maxim log_repo_id' '.plugins.[3].config.log_repo_id' '"repo-456"'

# Semantic cache plugin
assert_field_value 'plugins: semantic_cache name' '.plugins.[4].name' '"semantic_cache"'
assert_field_value 'plugins: semantic_cache provider' '.plugins.[4].config.provider' '"openai"'
assert_field_value 'plugins: semantic_cache embedding_model' '.plugins.[4].config.embedding_model' '"text-embedding-3-small"'
assert_field_value 'plugins: semantic_cache dimension' '.plugins.[4].config.dimension' '1536'
assert_field_value 'plugins: semantic_cache threshold' '.plugins.[4].config.threshold' '0.85'
assert_field_value 'plugins: semantic_cache ttl' '.plugins.[4].config.ttl' '"10m"'
assert_field_value 'plugins: semantic_cache conversation_history_threshold' '.plugins.[4].config.conversation_history_threshold' '5'
assert_field_value 'plugins: semantic_cache cache_by_model' '.plugins.[4].config.cache_by_model' 'true'
assert_field_value 'plugins: semantic_cache cache_by_provider' '.plugins.[4].config.cache_by_provider' 'false'
assert_field_value 'plugins: semantic_cache exclude_system_prompt' '.plugins.[4].config.exclude_system_prompt' 'true'
assert_field_value 'plugins: semantic_cache vector_store_namespace' '.plugins.[4].config.vector_store_namespace' '"bifrost-cache"'

# OTEL plugin
assert_field_value 'plugins: otel name' '.plugins.[5].name' '"otel"'
assert_field_value 'plugins: otel service_name' '.plugins.[5].config.service_name' '"bifrost-test"'
assert_field_value 'plugins: otel collector_url' '.plugins.[5].config.collector_url' '"otel-collector:4317"'
assert_field_value 'plugins: otel trace_type' '.plugins.[5].config.trace_type' '"genai_extension"'
assert_field_value 'plugins: otel protocol' '.plugins.[5].config.protocol' '"grpc"'
assert_field_value 'plugins: otel metrics_enabled' '.plugins.[5].config.metrics_enabled' 'true'
assert_field_value 'plugins: otel metrics_endpoint' '.plugins.[5].config.metrics_endpoint' '"otel-collector:4317"'
assert_field_value 'plugins: otel metrics_push_interval' '.plugins.[5].config.metrics_push_interval' '30'
assert_field 'plugins: otel headers' '.plugins.[5].config.headers'
assert_field_value 'plugins: otel tls_ca_cert' '.plugins.[5].config.tls_ca_cert' '"/certs/ca.pem"'
assert_field_value 'plugins: otel insecure' '.plugins.[5].config.insecure' 'true'

# Datadog plugin
assert_field_value 'plugins: datadog name' '.plugins.[6].name' '"datadog"'
assert_field_value 'plugins: datadog service_name' '.plugins.[6].config.service_name' '"bifrost-dd"'
assert_field_value 'plugins: datadog ml_app' '.plugins.[6].config.ml_app' '"bifrost-ml"'
assert_field_value 'plugins: datadog agent_addr' '.plugins.[6].config.agent_addr' '"dd-agent:8126"'
assert_field_value 'plugins: datadog dogstatsd_addr' '.plugins.[6].config.dogstatsd_addr' '"dd-agent:8125"'
assert_field_value 'plugins: datadog env' '.plugins.[6].config.env' '"staging"'
assert_field_value 'plugins: datadog version' '.plugins.[6].config.version' '"1.0.0"'
assert_field 'plugins: datadog custom_tags' '.plugins.[6].config.custom_tags'
assert_field_value 'plugins: datadog enable_metrics' '.plugins.[6].config.enable_metrics' 'true'
assert_field_value 'plugins: datadog enable_traces' '.plugins.[6].config.enable_traces' 'true'
assert_field_value 'plugins: datadog enable_llm_obs' '.plugins.[6].config.enable_llm_obs' 'true'
assert_field_value 'plugins: datadog disable_content_logging' '.plugins.[6].config.disable_content_logging' 'false'
assert_field_value 'plugins: datadog agentless' '.plugins.[6].config.agentless' 'true'
assert_field_value 'plugins: datadog api_key' '.plugins.[6].config.api_key' '"env.DD_API_KEY"'
assert_field_value 'plugins: datadog site' '.plugins.[6].config.site' '"datadoghq.com"'
assert_field 'plugins: datadog request_headers' '.plugins.[6].config.request_headers'

# Custom plugin
assert_field_value 'plugins: custom name' '.plugins.[7].name' '"my-plugin"'
assert_field_value 'plugins: custom path' '.plugins.[7].path' '"/plugins/my-plugin.so"'
assert_field_value 'plugins: custom version' '.plugins.[7].version' '2'
assert_field 'plugins: custom config' '.plugins.[7].config'

###############################################################################
# 7. MCP Configuration
###############################################################################
echo ""
echo -e "${CYAN}🔧 7/10 - MCP Configuration${NC}"
echo "-----------------------------"

cat > "$TMPDIR/values-mcp.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  mcp:
    enabled: true
    toolSyncInterval: "10m"
    maxProtocolVersion: "auto"
    clientConfigs:
      - name: "stdio-server"
        connectionType: "stdio"
        clientId: "client-1"
        isCodeModeClient: true
        serverTypeOnSlug: "disabled"
        toolSyncInterval: "5m"
        maxProtocolVersion: "2025-06-18"
        isPingAvailable: false
        toolPricing:
          search: 0.05
        stdioConfig:
          command: "/usr/bin/mcp-server"
          args:
            - "--port"
            - "3000"
          envs:
            - "MCP_TOKEN=abc"
      - name: "http-server"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.example.com/v1"
      - name: "ws-server"
        connectionType: "websocket"
        websocketConfig:
          url: "wss://mcp.example.com/ws"
      - name: "per-user-headers-server"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.example.com/headers"
        authType: "per_user_headers"
        perUserHeaderKeys: ["Authorization", "X-Api-Key"]
      - name: "openapi-server"
        connectionType: "openapi"
        authType: "headers"
        openapiConfig:
          specUrl: "https://api.example.com/openapi.json"
          baseUrl: "https://api.example.com/v2"
          securityCredentials:
            bearerAuth:
              value: "env.API_TOKEN"
          includeDeprecated: true
          maxResponseBytes: 65536
    toolManagerConfig:
      toolExecutionTimeout: 60
      maxAgentDepth: 5
      codeModeBindingLevel: "server"
VALS

render_config "$TMPDIR/values-mcp.yaml"
assert_field 'mcp.client_configs' '.mcp.client_configs'

# stdio client
assert_field_value 'mcp client[0] name' '.mcp.client_configs.[0].name' '"stdio-server"'
assert_field_value 'mcp client[0] connection_type' '.mcp.client_configs.[0].connection_type' '"stdio"'
assert_field_value 'mcp client[0] stdio_config.command' '.mcp.client_configs.[0].stdio_config.command' '"/usr/bin/mcp-server"'
assert_field 'mcp client[0] stdio_config.args' '.mcp.client_configs.[0].stdio_config.args'
assert_field 'mcp client[0] stdio_config.envs' '.mcp.client_configs.[0].stdio_config.envs'

# http client (mapped to connection_string)
assert_field_value 'mcp client[1] name' '.mcp.client_configs.[1].name' '"http-server"'
assert_field_value 'mcp client[1] connection_type' '.mcp.client_configs.[1].connection_type' '"http"'
assert_field_value 'mcp client[1] connection_string' '.mcp.client_configs.[1].connection_string' '"https://mcp.example.com/v1"'

# websocket client (mapped to sse + connection_string)
assert_field_value 'mcp client[2] name' '.mcp.client_configs.[2].name' '"ws-server"'
assert_field_value 'mcp client[2] connection_type (ws->sse)' '.mcp.client_configs.[2].connection_type' '"sse"'
assert_field_value 'mcp client[2] connection_string' '.mcp.client_configs.[2].connection_string' '"wss://mcp.example.com/ws"'

# per_user_headers client
assert_field_value 'mcp client[3] auth_type' '.mcp.client_configs.[3].auth_type' '"per_user_headers"'
assert_field_value 'mcp client[3] per_user_header_keys[0]' '.mcp.client_configs.[3].per_user_header_keys.[0]' '"Authorization"'
assert_field_value 'mcp client[3] per_user_header_keys[1]' '.mcp.client_configs.[3].per_user_header_keys.[1]' '"X-Api-Key"'

# openapi client (openapiConfig -> openapi_config)
assert_field_value 'mcp client[4] connection_type' '.mcp.client_configs.[4].connection_type' '"openapi"'
assert_field_value 'mcp client[4] auth_type' '.mcp.client_configs.[4].auth_type' '"headers"'
assert_field_value 'mcp client[4] openapi_config.spec_url' '.mcp.client_configs.[4].openapi_config.spec_url' '"https://api.example.com/openapi.json"'
assert_field_value 'mcp client[4] openapi_config.base_url' '.mcp.client_configs.[4].openapi_config.base_url' '"https://api.example.com/v2"'
assert_field_value 'mcp client[4] openapi_config.security_credentials.bearerAuth.value' '.mcp.client_configs.[4].openapi_config.security_credentials.bearerAuth.value' '"env.API_TOKEN"'
assert_field_value 'mcp client[4] openapi_config.include_deprecated' '.mcp.client_configs.[4].openapi_config.include_deprecated' 'true'
assert_field_value 'mcp client[4] openapi_config.max_response_bytes' '.mcp.client_configs.[4].openapi_config.max_response_bytes' '65536'

# Tool manager config
assert_field_value 'mcp tool_manager_config.tool_execution_timeout' '.mcp.tool_manager_config.tool_execution_timeout' '60'
assert_field_value 'mcp tool_manager_config.max_agent_depth' '.mcp.tool_manager_config.max_agent_depth' '5'

# Gap 6a: Global tool sync interval
assert_field_value 'mcp tool_sync_interval' '.mcp.tool_sync_interval' '"10m"'
assert_field_value 'mcp max_protocol_version' '.mcp.max_protocol_version' '"auto"'

# Gap 6b: Per-client new fields
assert_field_value 'mcp client[0] client_id' '.mcp.client_configs.[0].client_id' '"client-1"'
assert_field_value 'mcp client[0] is_code_mode_client' '.mcp.client_configs.[0].is_code_mode_client' 'true'
assert_field_value 'mcp client[0] server_type_on_slug' '.mcp.client_configs.[0].server_type_on_slug' '"disabled"'
assert_field_value 'mcp client[0] tool_sync_interval' '.mcp.client_configs.[0].tool_sync_interval' '"5m"'
assert_field_value 'mcp client[0] max_protocol_version' '.mcp.client_configs.[0].max_protocol_version' '"2025-06-18"'
assert_field_value 'mcp client[0] is_ping_available' '.mcp.client_configs.[0].is_ping_available' 'false'
assert_field 'mcp client[0] tool_pricing' '.mcp.client_configs.[0].tool_pricing'
assert_field_value 'mcp client[0] tool_pricing.search' '.mcp.client_configs.[0].tool_pricing.search' '0.05'

# Gap 6c: Tool manager codeModeBindingLevel
assert_field_value 'mcp tool_manager_config.code_mode_binding_level' '.mcp.tool_manager_config.code_mode_binding_level' '"server"'

###############################################################################
# 8. Cluster, SCIM, Load Balancer, Guardrails, Audit Logs
###############################################################################
echo ""
echo -e "${CYAN}🌐 8/10 - Cluster, SCIM, LB, Guardrails, Audit Logs${NC}"
echo "-----------------------------------------------------"

cat > "$TMPDIR/values-cluster.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  cluster:
    enabled: true
    region: "us-east-1"
    peers:
      - "bifrost-0.bifrost-headless:7946"
      - "bifrost-1.bifrost-headless:7946"
    gossip:
      port: 7946
      config:
        timeoutSeconds: 10
        successThreshold: 3
        failureThreshold: 3
    discovery:
      enabled: true
      type: "kubernetes"
      allowedAddressSpace:
        - "10.0.0.0/8"
      k8sNamespace: "bifrost"
      k8sLabelSelector: "app=bifrost"
VALS

render_config "$TMPDIR/values-cluster.yaml"
assert_field_value 'cluster_config.enabled' '.cluster_config.enabled' 'true'
assert_field 'cluster_config.peers' '.cluster_config.peers'
assert_field_value 'cluster_config.gossip.port' '.cluster_config.gossip.port' '7946'
assert_field_value 'cluster_config.gossip.config.timeout_seconds' '.cluster_config.gossip.config.timeout_seconds' '10'
assert_field_value 'cluster_config.gossip.config.success_threshold' '.cluster_config.gossip.config.success_threshold' '3'
assert_field_value 'cluster_config.gossip.config.failure_threshold' '.cluster_config.gossip.config.failure_threshold' '3'
assert_field_value 'cluster_config.discovery.enabled' '.cluster_config.discovery.enabled' 'true'
assert_field_value 'cluster_config.discovery.type' '.cluster_config.discovery.type' '"kubernetes"'
assert_field 'cluster_config.discovery.allowed_address_space' '.cluster_config.discovery.allowed_address_space'
assert_field_value 'cluster_config.discovery.k8s_namespace' '.cluster_config.discovery.k8s_namespace' '"bifrost"'
assert_field_value 'cluster_config.discovery.k8s_label_selector' '.cluster_config.discovery.k8s_label_selector' '"app=bifrost"'

# Gap 7: Cluster region
assert_field_value 'cluster_config.region' '.cluster_config.region' '"us-east-1"'

# SCIM - Okta (baseline + attribute mappings)
cat > "$TMPDIR/values-scim-okta.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  scim:
    enabled: true
    provider: "okta"
    config:
      issuerUrl: "https://dev-123.okta.com/oauth2/default"
      clientId: "okta-client-id"
      clientSecret: "okta-client-secret"
      apiToken: "okta-api-token"
      audience: "api://default"
      userIdField: "sub"
      teamIdsField: "groups"
      rolesField: "roles"
      attributeRoleMappings:
        - attribute: "groups"
          value: "bifrost-admins"
          role: "admin"
      attributeTeamMappings:
        - attribute: "groups"
          value: "*"
          team: ""
      attributeBusinessUnitMappings:
        - attribute: "department"
          value: "platform"
          business_unit: "Platform"
VALS

render_config "$TMPDIR/values-scim-okta.yaml"
assert_field_value 'scim_config.enabled' '.scim_config.enabled' 'true'
assert_field_value 'scim_config.provider' '.scim_config.provider' '"okta"'
assert_field 'scim_config.config' '.scim_config.config'
assert_field 'scim_config.config.apiToken' '.scim_config.config.apiToken'
assert_field 'scim_config.config.clientSecret' '.scim_config.config.clientSecret'
assert_field_value 'scim_config (okta) attributeRoleMappings[0].attribute' '.scim_config.config.attributeRoleMappings.[0].attribute' '"groups"'
assert_field_value 'scim_config (okta) attributeRoleMappings[0].value' '.scim_config.config.attributeRoleMappings.[0].value' '"bifrost-admins"'
assert_field_value 'scim_config (okta) attributeRoleMappings[0].role' '.scim_config.config.attributeRoleMappings.[0].role' '"admin"'
assert_field_value 'scim_config (okta) attributeTeamMappings[0].attribute' '.scim_config.config.attributeTeamMappings.[0].attribute' '"groups"'
assert_field_value 'scim_config (okta) attributeTeamMappings[0].value' '.scim_config.config.attributeTeamMappings.[0].value' '"*"'
assert_field_value 'scim_config (okta) attributeBusinessUnitMappings[0].business_unit' '.scim_config.config.attributeBusinessUnitMappings.[0].business_unit' '"Platform"'

# SCIM - Entra (baseline + attribute mappings)
cat > "$TMPDIR/values-scim-entra.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  scim:
    enabled: true
    provider: "entra"
    config:
      tenantId: "tenant-uuid"
      clientId: "entra-client-id"
      clientSecret: "entra-secret"
      audience: "api://entra"
      appIdUri: "api://entra-client-id"
      userIdField: "oid"
      teamIdsField: "groups"
      rolesField: "roles"
      attributeRoleMappings:
        - attribute: "roles"
          value: "BifrostAdmin"
          role: "admin"
      attributeTeamMappings:
        - attribute: "groups"
          value: "11111111-2222-3333-4444-555555555555"
          team: "platform-team"
      attributeBusinessUnitMappings:
        - attribute: "department"
          value: "Platform"
          business_unit: "Platform BU"
VALS

render_config "$TMPDIR/values-scim-entra.yaml"
assert_field_value 'scim_config (entra) provider' '.scim_config.provider' '"entra"'
assert_field 'scim_config (entra) config' '.scim_config.config'
assert_field_value 'scim_config (entra) enabled' '.scim_config.enabled' 'true'
assert_field 'scim_config (entra) config.tenantId' '.scim_config.config.tenantId'
assert_field 'scim_config (entra) config.clientId' '.scim_config.config.clientId'
assert_field_value 'scim_config (entra) attributeRoleMappings[0].role' '.scim_config.config.attributeRoleMappings.[0].role' '"admin"'
assert_field_value 'scim_config (entra) attributeTeamMappings[0].team' '.scim_config.config.attributeTeamMappings.[0].team' '"platform-team"'
assert_field_value 'scim_config (entra) attributeBusinessUnitMappings[0].business_unit' '.scim_config.config.attributeBusinessUnitMappings.[0].business_unit' '"Platform BU"'

# SCIM - Keycloak (baseline + attribute mappings)
cat > "$TMPDIR/values-scim-keycloak.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  scim:
    enabled: true
    provider: "keycloak"
    config:
      serverUrl: "https://keycloak.example.com"
      realm: "bifrost-prod"
      clientId: "bifrost"
      clientSecret: "kc-secret"
      audience: "bifrost"
      userIdField: "sub"
      teamIdsField: "groups"
      rolesField: "roles"
      attributeRoleMappings:
        - attribute: "realm_access.roles"
          value: "bifrost-admin"
          role: "admin"
      attributeTeamMappings:
        - attribute: "groups"
          value: "platform"
          team: "platform-team"
      attributeBusinessUnitMappings:
        - attribute: "department"
          value: "platform"
          business_unit: "Platform"
VALS

render_config "$TMPDIR/values-scim-keycloak.yaml"
assert_field_value 'scim_config (keycloak) provider' '.scim_config.provider' '"keycloak"'
assert_field_value 'scim_config (keycloak) serverUrl' '.scim_config.config.serverUrl' '"https://keycloak.example.com"'
assert_field_value 'scim_config (keycloak) realm' '.scim_config.config.realm' '"bifrost-prod"'
assert_field_value 'scim_config (keycloak) attributeRoleMappings[0].attribute' '.scim_config.config.attributeRoleMappings.[0].attribute' '"realm_access.roles"'
assert_field_value 'scim_config (keycloak) attributeRoleMappings[0].role' '.scim_config.config.attributeRoleMappings.[0].role' '"admin"'
assert_field_value 'scim_config (keycloak) attributeTeamMappings[0].team' '.scim_config.config.attributeTeamMappings.[0].team' '"platform-team"'
assert_field_value 'scim_config (keycloak) attributeBusinessUnitMappings[0].business_unit' '.scim_config.config.attributeBusinessUnitMappings.[0].business_unit' '"Platform"'

# SCIM - Zitadel (baseline + attribute mappings)
cat > "$TMPDIR/values-scim-zitadel.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  scim:
    enabled: true
    provider: "zitadel"
    config:
      domain: "my-instance.zitadel.cloud"
      clientId: "zitadel-client-id"
      clientSecret: "zitadel-secret"
      projectId: "project-uuid"
      audience: "zitadel-client-id"
      serviceAccountClientId: "sa-client-id"
      serviceAccountClientSecret: "sa-client-secret"
      teamIdsField: "groups"
      attributeRoleMappings:
        - attribute: "urn:zitadel:iam:org:project:roles"
          value: "admin"
          role: "admin"
      attributeTeamMappings:
        - attribute: "groups"
          value: "platform"
          team: "platform-team"
      attributeBusinessUnitMappings:
        - attribute: "department"
          value: "Engineering"
          business_unit: "Engineering"
VALS

render_config "$TMPDIR/values-scim-zitadel.yaml"
assert_field_value 'scim_config (zitadel) provider' '.scim_config.provider' '"zitadel"'
assert_field_value 'scim_config (zitadel) domain' '.scim_config.config.domain' '"my-instance.zitadel.cloud"'
assert_field 'scim_config (zitadel) clientId' '.scim_config.config.clientId'
assert_field 'scim_config (zitadel) serviceAccountClientId' '.scim_config.config.serviceAccountClientId'
assert_field_value 'scim_config (zitadel) attributeRoleMappings[0].attribute' '.scim_config.config.attributeRoleMappings.[0].attribute' '"urn:zitadel:iam:org:project:roles"'
assert_field_value 'scim_config (zitadel) attributeRoleMappings[0].role' '.scim_config.config.attributeRoleMappings.[0].role' '"admin"'
assert_field_value 'scim_config (zitadel) attributeTeamMappings[0].team' '.scim_config.config.attributeTeamMappings.[0].team' '"platform-team"'
assert_field_value 'scim_config (zitadel) attributeBusinessUnitMappings[0].business_unit' '.scim_config.config.attributeBusinessUnitMappings.[0].business_unit' '"Engineering"'

# SCIM - Google Workspace (baseline + attribute mappings)
cat > "$TMPDIR/values-scim-google.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  scim:
    enabled: true
    provider: "google"
    config:
      domain: "example.com"
      clientId: "google-client-id"
      clientSecret: "google-secret"
      credentialMode: "env"
      serviceAccountEnvVar: "env.GOOGLE_SA_JSON"
      adminEmail: "admin@example.com"
      audience: "google-client-id"
      teamIdsField: "groups"
      attributeRoleMappings:
        - attribute: "groups"
          value: "bifrost-admins@example.com"
          role: "admin"
      attributeTeamMappings:
        - attribute: "groups"
          value: "*"
          team: ""
      attributeBusinessUnitMappings:
        - attribute: "department"
          value: "Engineering"
          business_unit: "Engineering"
VALS

render_config "$TMPDIR/values-scim-google.yaml"
assert_field_value 'scim_config (google) provider' '.scim_config.provider' '"google"'
assert_field_value 'scim_config (google) domain' '.scim_config.config.domain' '"example.com"'
assert_field_value 'scim_config (google) credentialMode' '.scim_config.config.credentialMode' '"env"'
assert_field 'scim_config (google) serviceAccountEnvVar' '.scim_config.config.serviceAccountEnvVar'
assert_field 'scim_config (google) adminEmail' '.scim_config.config.adminEmail'
assert_field_value 'scim_config (google) attributeRoleMappings[0].role' '.scim_config.config.attributeRoleMappings.[0].role' '"admin"'
assert_field_value 'scim_config (google) attributeTeamMappings[0].value' '.scim_config.config.attributeTeamMappings.[0].value' '"*"'
assert_field_value 'scim_config (google) attributeBusinessUnitMappings[0].business_unit' '.scim_config.config.attributeBusinessUnitMappings.[0].business_unit' '"Engineering"'

# Load Balancer
cat > "$TMPDIR/values-lb.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  loadBalancer:
    enabled: true
    directionSelectionEnabled: true
    routeSelectionEnabled: false
    appendFallbacksToPinned: true
    rerouteFailedDirections: true
    pruneFailedFallbacks: true
    rerouteTarget: fallbacks
    historyEnabled: false
    historyRetentionDays: 14
    snapshotPersistIntervalSeconds: 600
VALS

render_config "$TMPDIR/values-lb.yaml"
assert_field_value 'load_balancer_config.direction_selection_enabled' '.load_balancer_config.direction_selection_enabled' 'true'
assert_field_value 'load_balancer_config.route_selection_enabled' '.load_balancer_config.route_selection_enabled' 'false'
assert_field_value 'load_balancer_config.append_fallbacks_to_pinned' '.load_balancer_config.append_fallbacks_to_pinned' 'true'
assert_field_value 'load_balancer_config.reroute_failed_directions' '.load_balancer_config.reroute_failed_directions' 'true'
assert_field_value 'load_balancer_config.prune_failed_fallbacks' '.load_balancer_config.prune_failed_fallbacks' 'true'
assert_field_value 'load_balancer_config.reroute_target' '.load_balancer_config.reroute_target' '"fallbacks"'
assert_field_value 'load_balancer_config.history_enabled' '.load_balancer_config.history_enabled' 'false'
assert_field_value 'load_balancer_config.history_retention_days' '.load_balancer_config.history_retention_days' '14'
assert_field_value 'load_balancer_config.snapshot_persist_interval_seconds' '.load_balancer_config.snapshot_persist_interval_seconds' '600'

# Guardrails
cat > "$TMPDIR/values-guardrails.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  guardrails:
    rules:
      - id: 1
        name: "Block PII"
        description: "Block PII in requests"
        enabled: true
        target: "mcp"
        cel_expression: 'mcp_client == "github" && mcp_tool == "create_issue"'
        apply_to: "input"
        sampling_rate: 100
        timeout: 1000
        stream_replay_event_interval_ms: 25
        provider_config_ids:
          - 1
      - id: 2
        name: "Current input only"
        enabled: true
        target: "llm"
        cel_expression: 'provider == "openai"'
        apply_to: "input"
        send_all_conversation_turns: false
        max_turns_to_send: 0
        exclude_system_prompt: true
        fail_closed: true
        provider_config_ids:
          - 1
    providers:
      - id: 1
        provider_name: "bedrock"
        policy_name: "content-filter"
        enabled: true
        timeout: 5000
        config:
          guardrailId: "abc"
VALS

render_config "$TMPDIR/values-guardrails.yaml"
assert_field 'guardrails_config.guardrail_rules' '.guardrails_config.guardrail_rules'
assert_field_value 'guardrails rule[0].id' '.guardrails_config.guardrail_rules.[0].id' '1'
assert_field_value 'guardrails rule[0].name' '.guardrails_config.guardrail_rules.[0].name' '"Block PII"'
assert_field_value 'guardrails rule[0].description' '.guardrails_config.guardrail_rules.[0].description' '"Block PII in requests"'
assert_field_value 'guardrails rule[0].enabled' '.guardrails_config.guardrail_rules.[0].enabled' 'true'
assert_field_value 'guardrails rule[0].target' '.guardrails_config.guardrail_rules.[0].target' '"mcp"'
assert_field_value 'guardrails rule[0].apply_to' '.guardrails_config.guardrail_rules.[0].apply_to' '"input"'
assert_field_value 'guardrails rule[0].sampling_rate' '.guardrails_config.guardrail_rules.[0].sampling_rate' '100'
assert_field_value 'guardrails rule[0].timeout' '.guardrails_config.guardrail_rules.[0].timeout' '1000'
assert_field_value 'guardrails rule[0].stream_replay_event_interval_ms' '.guardrails_config.guardrail_rules.[0].stream_replay_event_interval_ms' '25'
assert_field 'guardrails rule[0].provider_config_ids' '.guardrails_config.guardrail_rules.[0].provider_config_ids'
assert_field_value 'guardrails rule[1].send_all_conversation_turns' '.guardrails_config.guardrail_rules.[1].send_all_conversation_turns' 'false'
assert_field_value 'guardrails rule[1].max_turns_to_send' '.guardrails_config.guardrail_rules.[1].max_turns_to_send' '0'
assert_field_value 'guardrails rule[1].exclude_system_prompt' '.guardrails_config.guardrail_rules.[1].exclude_system_prompt' 'true'
assert_field_value 'guardrails rule[1].fail_closed' '.guardrails_config.guardrail_rules.[1].fail_closed' 'true'

assert_field 'guardrails_config.guardrail_providers' '.guardrails_config.guardrail_providers'
assert_field_value 'guardrails provider[0].id' '.guardrails_config.guardrail_providers.[0].id' '1'
assert_field_value 'guardrails provider[0].provider_name' '.guardrails_config.guardrail_providers.[0].provider_name' '"bedrock"'
assert_field_value 'guardrails provider[0].policy_name' '.guardrails_config.guardrail_providers.[0].policy_name' '"content-filter"'
assert_field_value 'guardrails provider[0].enabled' '.guardrails_config.guardrail_providers.[0].enabled' 'true'
assert_field_value 'guardrails provider[0].timeout' '.guardrails_config.guardrail_providers.[0].timeout' '5000'
assert_field 'guardrails provider[0].config' '.guardrails_config.guardrail_providers.[0].config'

# Audit Logs
cat > "$TMPDIR/values-audit.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  auditLogs:
    disabled: false
    hmacKey: "my-hmac-secret-key-32-bytes-long!"
VALS

render_config "$TMPDIR/values-audit.yaml"
assert_field_value 'audit_logs.disabled' '.audit_logs.disabled' 'false'
assert_field_value 'audit_logs.hmac_key' '.audit_logs.hmac_key' '"my-hmac-secret-key-32-bytes-long!"'

cat > "$TMPDIR/values-audit-connectors.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  auditLogs:
    omitIpAddresses: true
    retentionDays: 365
    includeReads: true
    hmacKeys:
      - id: "2026-q4"
        key: "env.AUDIT_HMAC_KEY_2026Q4"
    activeKeyId: "2026-q4"
    connectors:
      - type: splunk
        enabled: true
        config:
          endpoint: "https://splunk.example.com:8088"
          token: "env.SPLUNK_HEC_TOKEN"
          sourcetype: "bifrost:audit"
          indexer_ack: true
      - type: sumologic
        enabled: true
        config:
          url:
            env_var: SUMO_HTTP_SOURCE_URL
            from_env: true
      - type: datadog
        enabled: true
        config:
          site: "datadoghq.eu"
          api_key:
            env_var: DD_API_KEY
            from_env: true
          service: "bifrost-prod"
          ddtags: "env:prod"
      - type: securitylake
        enabled: true
        config:
          location: "s3://aws-security-data-lake-us-east-1-abc/ext/bifrost/"
          region: "us-east-1"
          account_id: "123456789012"
          role_arn: "arn:aws:iam::123456789012:role/AmazonSecurityLake-Provider-bifrost"
          external_id: "env.SECURITY_LAKE_EXTERNAL_ID"
          flush_interval_seconds: 300
VALS

# disabled is unset here, so this also proves audit_logs renders without it.
render_config "$TMPDIR/values-audit-connectors.yaml"
assert_field_value 'audit_logs.omit_ip_addresses' '.audit_logs.omit_ip_addresses' 'true'
assert_field_value 'audit_logs.retention_days' '.audit_logs.retention_days' '365'
assert_field_value 'audit_logs.include_reads' '.audit_logs.include_reads' 'true'
assert_field_value 'audit_logs.hmac_keys[0].id' '.audit_logs.hmac_keys.[0].id' '"2026-q4"'
assert_field_value 'audit_logs.hmac_keys[0].key' '.audit_logs.hmac_keys.[0].key' '"env.AUDIT_HMAC_KEY_2026Q4"'
assert_field_value 'audit_logs.active_key_id' '.audit_logs.active_key_id' '"2026-q4"'
assert_field_value 'audit_logs.connectors[0].type' '.audit_logs.connectors.[0].type' '"splunk"'
assert_field_value 'audit_logs.connectors[0].enabled' '.audit_logs.connectors.[0].enabled' 'true'
assert_field_value 'audit_logs.connectors[0].config.token' '.audit_logs.connectors.[0].config.token' '"env.SPLUNK_HEC_TOKEN"'
assert_field_value 'audit_logs.connectors[0].config.indexer_ack' '.audit_logs.connectors.[0].config.indexer_ack' 'true'
assert_field_value 'audit_logs.connectors[1].config.url.env_var' '.audit_logs.connectors.[1].config.url.env_var' '"SUMO_HTTP_SOURCE_URL"'
assert_field_value 'audit_logs.connectors[2].type' '.audit_logs.connectors.[2].type' '"datadog"'
assert_field_value 'audit_logs.connectors[2].config.site' '.audit_logs.connectors.[2].config.site' '"datadoghq.eu"'
assert_field_value 'audit_logs.connectors[2].config.api_key.env_var' '.audit_logs.connectors.[2].config.api_key.env_var' '"DD_API_KEY"'
assert_field_value 'audit_logs.connectors[2].config.service' '.audit_logs.connectors.[2].config.service' '"bifrost-prod"'
assert_field_value 'audit_logs.connectors[3].config.account_id' '.audit_logs.connectors.[3].config.account_id' '"123456789012"'
assert_field_value 'audit_logs.connectors[3].config.flush_interval_seconds' '.audit_logs.connectors.[3].config.flush_interval_seconds' '300'

# An explicit empty list must render, so a config.json source of truth can prune stored connectors.
render_config <(printf 'bifrost:\n  auditLogs:\n    connectors: []\n')
assert_field_value 'audit_logs.connectors [] is kept' '.audit_logs.connectors' '[]'

# Key setups the gateway starts with must render. One key signs on its own, and an empty
# hmacKey is dropped, so neither needs activeKeyId.
render_config <(printf 'bifrost:\n  auditLogs:\n    hmacKeys: [{id: k1, key: "env.AK_ONE"}]\n')
assert_field_value 'audit_logs one hmac_keys entry needs no active_key_id' '.audit_logs.hmac_keys.[0].id' '"k1"'
render_config <(printf 'bifrost:\n  auditLogs:\n    hmacKey: ""\n    hmacKeys: [{id: k1, key: "env.AK_ONE"}]\n')
assert_field_value 'audit_logs empty hmacKey plus one hmac_keys entry needs no active_key_id' '.audit_logs.hmac_keys.[0].id' '"k1"'
render_config <(printf 'bifrost:\n  auditLogs:\n    hmacKey: "env.AK_DEFAULT"\n    hmacKeys: [{id: k1, key: "env.AK_ONE"}]\n    activeKeyId: default\n')
assert_field_value 'audit_logs active_key_id may name hmacKey as default' '.audit_logs.active_key_id' '"default"'

# Each case must fail to render and name the reason in the error.
while IFS='|' read -r name expected args; do
  # shellcheck disable=SC2086
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 $args > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "$name is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected an error mentioning $expected${NC}"
  elif grep -q -- "$expected" "$TMPDIR/render-err.txt"; then
    report_result "$name is rejected" 0
  else
    report_result "$name is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done << 'CASES'
audit_logs.connectors with two splunk entries|more than one entry of type 'splunk'|--set bifrost.auditLogs.connectors[0].type=splunk --set bifrost.auditLogs.connectors[1].type=splunk
audit_logs.connectors enabled splunk without token|token|--set bifrost.auditLogs.connectors[0].type=splunk --set bifrost.auditLogs.connectors[0].enabled=true --set bifrost.auditLogs.connectors[0].config.endpoint=https://splunk.example.com:8088
audit_logs.connectors enabled splunk on http without allow_http|allow_http|--set bifrost.auditLogs.connectors[0].type=splunk --set bifrost.auditLogs.connectors[0].enabled=true --set bifrost.auditLogs.connectors[0].config.endpoint=http://splunk.example.com:8088 --set bifrost.auditLogs.connectors[0].config.token=env.T
audit_logs.connectors unknown type|value must be one of 'splunk'|--set bifrost.auditLogs.connectors[0].type=elastic
audit_logs.connectors unknown splunk field|additional properties|--set bifrost.auditLogs.connectors[0].type=splunk --set bifrost.auditLogs.connectors[0].config.hec_url=x
audit_logs.connectors enabled sumologic url with from_env false|url|--set bifrost.auditLogs.connectors[0].type=sumologic --set bifrost.auditLogs.connectors[0].enabled=true --set bifrost.auditLogs.connectors[0].config.url.env_var=SUMO_URL --set bifrost.auditLogs.connectors[0].config.url.from_env=false
audit_logs.connectors enabled datadog without api_key|api_key|--set bifrost.auditLogs.connectors[0].type=datadog --set bifrost.auditLogs.connectors[0].enabled=true --set bifrost.auditLogs.connectors[0].config.site=datadoghq.com
audit_logs.connectors enabled datadog on http intake_url without allow_http|allow_http|--set bifrost.auditLogs.connectors[0].type=datadog --set bifrost.auditLogs.connectors[0].enabled=true --set bifrost.auditLogs.connectors[0].config.api_key=env.DD_API_KEY --set bifrost.auditLogs.connectors[0].config.intake_url=http://opw.internal:8282/api/v2/logs
audit_logs two hmac_keys without activeKeyId|activeKeyId|--set bifrost.auditLogs.hmacKeys[0].id=k1 --set bifrost.auditLogs.hmacKeys[0].key=env.AK_ONE --set bifrost.auditLogs.hmacKeys[1].id=k2 --set bifrost.auditLogs.hmacKeys[1].key=env.AK_TWO
audit_logs hmacKey plus one hmac_keys entry without activeKeyId|activeKeyId|--set bifrost.auditLogs.hmacKey=env.AK_DEFAULT --set bifrost.auditLogs.hmacKeys[0].id=k1 --set bifrost.auditLogs.hmacKeys[0].key=env.AK_ONE
logs_store r2 endpoint over http|/storage/logsStore/objectStorage/endpoint|--set storage.logsStore.enabled=true --set storage.logsStore.objectStorage.enabled=true --set storage.logsStore.objectStorage.type=r2 --set storage.logsStore.objectStorage.bucket=b --set storage.logsStore.objectStorage.accessKeyId=k --set storage.logsStore.objectStorage.secretAccessKey=s --set storage.logsStore.objectStorage.endpoint=http://acct.r2.cloudflarestorage.com
logs_store r2 endpoint with a bucket path|/storage/logsStore/objectStorage/endpoint|--set storage.logsStore.enabled=true --set storage.logsStore.objectStorage.enabled=true --set storage.logsStore.objectStorage.type=r2 --set storage.logsStore.objectStorage.bucket=b --set storage.logsStore.objectStorage.accessKeyId=k --set storage.logsStore.objectStorage.secretAccessKey=s --set storage.logsStore.objectStorage.endpoint=https://acct.r2.cloudflarestorage.com/b
logs_store r2 endpoint with credentials|/storage/logsStore/objectStorage/endpoint|--set storage.logsStore.enabled=true --set storage.logsStore.objectStorage.enabled=true --set storage.logsStore.objectStorage.type=r2 --set storage.logsStore.objectStorage.bucket=b --set storage.logsStore.objectStorage.accessKeyId=k --set storage.logsStore.objectStorage.secretAccessKey=s --set storage.logsStore.objectStorage.endpoint=https://u:p@acct.r2.cloudflarestorage.com
audit_logs r2 endpoint with a bucket path|/bifrost/auditLogs/objectStorage/endpoint|--set bifrost.auditLogs.objectStorage.type=r2 --set bifrost.auditLogs.objectStorage.bucket=b --set bifrost.auditLogs.objectStorage.accessKeyId=k --set bifrost.auditLogs.objectStorage.secretAccessKey=s --set bifrost.auditLogs.objectStorage.endpoint=https://acct.r2.cloudflarestorage.com/b
CASES

###############################################################################
# 9. Vector Store Types (weaviate, redis, qdrant, pinecone) with all fields
###############################################################################
echo ""
echo -e "${CYAN}🗄️  9/10 - Vector Store Config Fields${NC}"
echo "--------------------------------------"

# Weaviate with all fields
cat > "$TMPDIR/values-vs-weaviate.yaml" << 'VALS'
image:
  tag: v1.0.0
vectorStore:
  enabled: true
  type: weaviate
  weaviate:
    external:
      enabled: true
      scheme: https
      host: "weaviate.example.com:443"
      apiKey: "wv-api-key"
      grpcHost: "weaviate-grpc.example.com:443"
      grpcSecured: true
      timeout: "10s"
      className: "BifrostCache"
VALS

render_config "$TMPDIR/values-vs-weaviate.yaml"
assert_field_value 'vector_store.type (weaviate)' '.vector_store.type' '"weaviate"'
assert_field_value 'vector_store.enabled (weaviate)' '.vector_store.enabled' 'true'
assert_field_value 'weaviate config.scheme' '.vector_store.config.scheme' '"https"'
assert_field_value 'weaviate config.host' '.vector_store.config.host' '"weaviate.example.com:443"'
assert_field_value 'weaviate config.api_key' '.vector_store.config.api_key' '"wv-api-key"'
assert_field_value 'weaviate config.grpc_config.host' '.vector_store.config.grpc_config.host' '"weaviate-grpc.example.com:443"'
assert_field_value 'weaviate config.grpc_config.secured' '.vector_store.config.grpc_config.secured' 'true'
assert_field_value 'weaviate config.timeout' '.vector_store.config.timeout' '"10s"'
assert_field_value 'weaviate config.class_name' '.vector_store.config.class_name' '"BifrostCache"'

# Redis with all fields
cat > "$TMPDIR/values-vs-redis.yaml" << 'VALS'
image:
  tag: v1.0.0
vectorStore:
  enabled: true
  type: redis
  redis:
    external:
      enabled: true
      host: "redis.example.com"
      port: 6380
      username: "redisuser"
      password: "redispass"
      database: 3
      poolSize: 50
      maxActiveConns: 100
      minIdleConns: 5
      maxIdleConns: 20
      connMaxLifetime: "30m"
      connMaxIdleTime: "5m"
      dialTimeout: "5s"
      readTimeout: "3s"
      writeTimeout: "3s"
      contextTimeout: "10s"
VALS

render_config "$TMPDIR/values-vs-redis.yaml"
assert_field_value 'vector_store.type (redis)' '.vector_store.type' '"redis"'
assert_field_value 'redis config.addr' '.vector_store.config.addr' '"redis.example.com:6380"'
assert_field_value 'redis config.username' '.vector_store.config.username' '"redisuser"'
assert_field_value 'redis config.password' '.vector_store.config.password' '"redispass"'
assert_field_value 'redis config.db' '.vector_store.config.db' '3'
assert_field_value 'redis config.pool_size' '.vector_store.config.pool_size' '50'
assert_field_value 'redis config.max_active_conns' '.vector_store.config.max_active_conns' '100'
assert_field_value 'redis config.min_idle_conns' '.vector_store.config.min_idle_conns' '5'
assert_field_value 'redis config.max_idle_conns' '.vector_store.config.max_idle_conns' '20'
assert_field_value 'redis config.conn_max_lifetime' '.vector_store.config.conn_max_lifetime' '"30m"'
assert_field_value 'redis config.conn_max_idle_time' '.vector_store.config.conn_max_idle_time' '"5m"'
assert_field_value 'redis config.dial_timeout' '.vector_store.config.dial_timeout' '"5s"'
assert_field_value 'redis config.read_timeout' '.vector_store.config.read_timeout' '"3s"'
assert_field_value 'redis config.write_timeout' '.vector_store.config.write_timeout' '"3s"'
assert_field_value 'redis config.context_timeout' '.vector_store.config.context_timeout' '"10s"'

# Qdrant with all fields
cat > "$TMPDIR/values-vs-qdrant.yaml" << 'VALS'
image:
  tag: v1.0.0
vectorStore:
  enabled: true
  type: qdrant
  qdrant:
    external:
      enabled: true
      host: "qdrant.example.com"
      port: 6334
      apiKey: "qdrant-api-key"
      useTls: true
VALS

render_config "$TMPDIR/values-vs-qdrant.yaml"
assert_field_value 'vector_store.type (qdrant)' '.vector_store.type' '"qdrant"'
assert_field_value 'qdrant config.host' '.vector_store.config.host' '"qdrant.example.com"'
assert_field_value 'qdrant config.port' '.vector_store.config.port' '6334'
assert_field_value 'qdrant config.api_key' '.vector_store.config.api_key' '"qdrant-api-key"'
assert_field_value 'qdrant config.use_tls' '.vector_store.config.use_tls' 'true'

# Pinecone with all fields
cat > "$TMPDIR/values-vs-pinecone.yaml" << 'VALS'
image:
  tag: v1.0.0
vectorStore:
  enabled: true
  type: pinecone
  pinecone:
    external:
      enabled: true
      apiKey: "pinecone-api-key"
      indexHost: "my-index.svc.us-east1.pinecone.io"
VALS

render_config "$TMPDIR/values-vs-pinecone.yaml"
assert_field_value 'vector_store.type (pinecone)' '.vector_store.type' '"pinecone"'
assert_field_value 'pinecone config.api_key' '.vector_store.config.api_key' '"pinecone-api-key"'
assert_field_value 'pinecone config.index_host' '.vector_store.config.index_host' '"my-index.svc.us-east1.pinecone.io"'

###############################################################################
# 10. Config Store & Logs Store (sqlite + postgres)
###############################################################################
echo ""
echo -e "${CYAN}💾 10/10 - Config Store & Logs Store${NC}"
echo "--------------------------------------"

# SQLite stores
cat > "$TMPDIR/values-stores-sqlite.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: sqlite
  configStore:
    enabled: true
  logsStore:
    enabled: true
VALS

render_config "$TMPDIR/values-stores-sqlite.yaml"
assert_field_value 'config_store.type (sqlite)' '.config_store.type' '"sqlite"'
assert_field_value 'config_store.enabled' '.config_store.enabled' 'true'
assert_field 'config_store.config.path' '.config_store.config.path'
assert_field_value 'logs_store.type (sqlite)' '.logs_store.type' '"sqlite"'
assert_field_value 'logs_store.enabled' '.logs_store.enabled' 'true'
assert_field 'logs_store.config.path' '.logs_store.config.path'

# Postgres stores
cat > "$TMPDIR/values-stores-pg.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: postgres
  configStore:
    enabled: true
    maxIdleConns: 10
    maxOpenConns: 100
  logsStore:
    enabled: true
    maxIdleConns: 5
    maxOpenConns: 50
postgresql:
  enabled: true
  auth:
    username: bifrost
    password: testpass
    database: bifrost
VALS

render_config "$TMPDIR/values-stores-pg.yaml"
assert_field_value 'config_store.type (postgres)' '.config_store.type' '"postgres"'
assert_field 'config_store.config.host' '.config_store.config.host'
assert_field 'config_store.config.port' '.config_store.config.port'
assert_field 'config_store.config.user' '.config_store.config.user'
assert_field 'config_store.config.password' '.config_store.config.password'
assert_field 'config_store.config.db_name' '.config_store.config.db_name'
assert_field 'config_store.config.ssl_mode' '.config_store.config.ssl_mode'
assert_field_value 'config_store.config.max_idle_conns' '.config_store.config.max_idle_conns' '10'
assert_field_value 'config_store.config.max_open_conns' '.config_store.config.max_open_conns' '100'
assert_field_value 'logs_store.type (postgres)' '.logs_store.type' '"postgres"'
assert_field_value 'logs_store.config.max_idle_conns' '.logs_store.config.max_idle_conns' '5'
assert_field_value 'logs_store.config.max_open_conns' '.logs_store.config.max_open_conns' '50'

###############################################################################
# Object Storage (logsStore.objectStorage)
###############################################################################

# S3 with inline credentials — exercises camelCase → snake_case mapping in _helpers.tpl
cat > "$TMPDIR/values-objstore-s3.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: sqlite
  configStore:
    enabled: true
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: s3
      bucket: "bifrost-logs"
      prefix: "prod"
      compress: true
      format: json
      compression: gzip
      region: "us-east-1"
      endpoint: "https://minio.internal:9000"
      accessKeyId: "AKIA..."
      secretAccessKey: "secret"
      roleArn: "arn:aws:iam::123:role/bifrost"
      forcePathStyle: true
VALS

render_config "$TMPDIR/values-objstore-s3.yaml"
assert_field_value 'logs_store.object_storage.type (s3)' '.logs_store.object_storage.type' '"s3"'
assert_field_value 'logs_store.object_storage.bucket' '.logs_store.object_storage.bucket' '"bifrost-logs"'
assert_field_value 'logs_store.object_storage.prefix' '.logs_store.object_storage.prefix' '"prod"'
assert_field_value 'logs_store.object_storage.compress' '.logs_store.object_storage.compress' 'true'
assert_field_value 'logs_store.object_storage.region' '.logs_store.object_storage.region' '"us-east-1"'
assert_field_value 'logs_store.object_storage.endpoint' '.logs_store.object_storage.endpoint' '"https://minio.internal:9000"'
assert_field_value 'logs_store.object_storage.access_key_id' '.logs_store.object_storage.access_key_id' '"AKIA..."'
assert_field_value 'logs_store.object_storage.secret_access_key' '.logs_store.object_storage.secret_access_key' '"secret"'
assert_field_value 'logs_store.object_storage.role_arn' '.logs_store.object_storage.role_arn' '"arn:aws:iam::123:role/bifrost"'
assert_field_value 'logs_store.object_storage.force_path_style' '.logs_store.object_storage.force_path_style' 'true'
assert_field_value 'logs_store.object_storage.format (s3)' '.logs_store.object_storage.format' '"json"'
assert_field_value 'logs_store.object_storage.compression (s3)' '.logs_store.object_storage.compression' '"gzip"'

# S3 with existingSecret — exercises env.BIFROST_OBJECT_STORAGE_* substitution path
cat > "$TMPDIR/values-objstore-s3-secret.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: sqlite
  configStore:
    enabled: true
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: s3
      bucket: "bifrost-logs"
      existingSecret: "bifrost-os-creds"
      accessKeyIdKey: "access-key-id"
      secretAccessKeyKey: "secret-access-key"
      sessionTokenKey: "session-token"
      roleArnKey: "role-arn"
VALS

render_config "$TMPDIR/values-objstore-s3-secret.yaml"
assert_field_value 'logs_store.object_storage.access_key_id (env)' '.logs_store.object_storage.access_key_id' '"env.BIFROST_OBJECT_STORAGE_ACCESS_KEY_ID"'
assert_field_value 'logs_store.object_storage.secret_access_key (env)' '.logs_store.object_storage.secret_access_key' '"env.BIFROST_OBJECT_STORAGE_SECRET_ACCESS_KEY"'
assert_field_value 'logs_store.object_storage.session_token (env)' '.logs_store.object_storage.session_token' '"env.BIFROST_OBJECT_STORAGE_SESSION_TOKEN"'
assert_field_value 'logs_store.object_storage.role_arn (env)' '.logs_store.object_storage.role_arn' '"env.BIFROST_OBJECT_STORAGE_ROLE_ARN"'

# R2 uses a distinct backend type with inline or existing Secret credentials.
cat > "$TMPDIR/values-objstore-r2.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: r2
      bucket: bifrost-r2
      endpoint: https://account.r2.cloudflarestorage.com
      accessKeyId: r2-access-key
      secretAccessKey: r2-secret-key
      compress: true
bifrost:
  auditLogs:
    objectStorage:
      type: r2
      bucket: bifrost-audit-r2
      endpoint: https://account.eu.r2.cloudflarestorage.com
      accessKeyId: env.R2_ACCESS_KEY_ID
      secretAccessKey: env.R2_SECRET_ACCESS_KEY
VALS
render_config "$TMPDIR/values-objstore-r2.yaml"
assert_field_value 'R2 backend' '.logs_store.object_storage.type' '"r2"'
assert_field_value 'R2 endpoint' '.logs_store.object_storage.endpoint' '"https://account.r2.cloudflarestorage.com"'
assert_field_value 'R2 access key' '.logs_store.object_storage.access_key_id' '"r2-access-key"'
assert_field_value 'R2 secret key' '.logs_store.object_storage.secret_access_key' '"r2-secret-key"'
assert_field_value 'R2 compression' '.logs_store.object_storage.compress' 'true'
assert_field_value 'R2 audit backend' '.audit_logs.object_storage.type' '"r2"'
assert_field_value 'R2 audit endpoint' '.audit_logs.object_storage.endpoint' '"https://account.eu.r2.cloudflarestorage.com"'
assert_field_value 'R2 audit access key' '.audit_logs.object_storage.access_key_id' '"env.R2_ACCESS_KEY_ID"'
assert_field_value 'R2 audit secret key' '.audit_logs.object_storage.secret_access_key' '"env.R2_SECRET_ACCESS_KEY"'
# R2 credentials from an existing Secret. The chart renders a StatefulSet for
# sqlite with persistence and a Deployment otherwise, so check both workloads.
check_r2_workload_secret_refs() {
  local kind=$1
  if python3 - "$TMPDIR/rendered.yaml" "$kind" << 'PYR2'
import sys, yaml
for doc in yaml.safe_load_all(open(sys.argv[1])):
    if doc and doc.get('kind') == sys.argv[2]:
        env = {entry['name']: entry for entry in doc['spec']['template']['spec']['containers'][0]['env']}
        for name, key in [('ACCESS_KEY_ID', 'access-key-id'), ('SECRET_ACCESS_KEY', 'secret-access-key'), ('SESSION_TOKEN', 'token')]:
            ref = env['BIFROST_OBJECT_STORAGE_' + name]['valueFrom']['secretKeyRef']
            assert ref['name'] == 'r2-credentials' and ref['key'] == key
        break
else:
    raise AssertionError(sys.argv[2] + ' not rendered')
PYR2
  then
    report_result "R2 $kind Secret references" 0
  else
    report_result "R2 $kind Secret references" 1
  fi
}
cat > "$TMPDIR/values-objstore-r2-secret.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: r2
      bucket: bifrost-r2
      endpoint: https://account.r2.cloudflarestorage.com
      existingSecret: r2-credentials
      sessionTokenKey: token
VALS
render_config "$TMPDIR/values-objstore-r2-secret.yaml"
assert_field_value 'R2 access key (env)' '.logs_store.object_storage.access_key_id' '"env.BIFROST_OBJECT_STORAGE_ACCESS_KEY_ID"'
assert_field_value 'R2 secret key (env)' '.logs_store.object_storage.secret_access_key' '"env.BIFROST_OBJECT_STORAGE_SECRET_ACCESS_KEY"'
assert_field_value 'R2 session token (env)' '.logs_store.object_storage.session_token' '"env.BIFROST_OBJECT_STORAGE_SESSION_TOKEN"'
check_r2_workload_secret_refs StatefulSet
cat > "$TMPDIR/values-objstore-r2-secret-deployment.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  persistence:
    enabled: false
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: r2
      bucket: bifrost-r2
      endpoint: https://account.r2.cloudflarestorage.com
      existingSecret: r2-credentials
      sessionTokenKey: token
VALS
render_config "$TMPDIR/values-objstore-r2-secret-deployment.yaml"
check_r2_workload_secret_refs Deployment

# GCS — exercises project_id + credentials_json mapping
cat > "$TMPDIR/values-objstore-gcs.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: sqlite
  configStore:
    enabled: true
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: gcs
      bucket: "bifrost-gcs-bucket"
      projectId: "my-gcp-project"
      credentialsJson: "/etc/gcs/creds.json"
      format: json
      compression: gzip
VALS

render_config "$TMPDIR/values-objstore-gcs.yaml"
assert_field_value 'logs_store.object_storage.type (gcs)' '.logs_store.object_storage.type' '"gcs"'
assert_field_value 'logs_store.object_storage.bucket (gcs)' '.logs_store.object_storage.bucket' '"bifrost-gcs-bucket"'
assert_field_value 'logs_store.object_storage.project_id' '.logs_store.object_storage.project_id' '"my-gcp-project"'
assert_field_value 'logs_store.object_storage.credentials_json' '.logs_store.object_storage.credentials_json' '"/etc/gcs/creds.json"'
assert_field_value 'logs_store.object_storage.format (gcs)' '.logs_store.object_storage.format' '"json"'
assert_field_value 'logs_store.object_storage.compression (gcs)' '.logs_store.object_storage.compression' '"gzip"'

# Azure Blob: both workload templates, inline/secret authentication, and identity.
for workload in Deployment StatefulSet; do
  persistence=false
  if [ "$workload" = StatefulSet ]; then persistence=true; fi

  cat > "$TMPDIR/values-objstore-azure-inline.yaml" << VALS
storage:
  mode: sqlite
  persistence:
    enabled: $persistence
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: azure
      bucket: bifrost-logs
      prefix: prod
      connectionString: "UseDevelopmentStorage=true"
      format: parquet
      compression: zstd
bifrost:
  auditLogs:
    objectStorage:
      type: azure
      bucket: bifrost-audit
      connectionString: "UseDevelopmentStorage=true"
      compress: true
VALS
  render_config "$TMPDIR/values-objstore-azure-inline.yaml"
  assert_field_value "$workload Azure logs type" '.logs_store.object_storage.type' '"azure"'
  assert_field_value "$workload Azure logs container" '.logs_store.object_storage.bucket' '"bifrost-logs"'
  assert_field_value "$workload Azure logs prefix" '.logs_store.object_storage.prefix' '"prod"'
  assert_field_value "$workload Azure logs connection string" '.logs_store.object_storage.connection_string' '"UseDevelopmentStorage=true"'
  assert_field_value "$workload Azure logs Parquet" '.logs_store.object_storage.format' '"parquet"'
  assert_field_value "$workload Azure logs compression" '.logs_store.object_storage.compression' '"zstd"'
  assert_field_value "$workload Azure audit type" '.audit_logs.object_storage.type' '"azure"'
  assert_field_value "$workload Azure audit container" '.audit_logs.object_storage.bucket' '"bifrost-audit"'
  assert_field_value "$workload Azure audit connection string" '.audit_logs.object_storage.connection_string' '"UseDevelopmentStorage=true"'
  assert_field_value "$workload Azure audit gzip" '.audit_logs.object_storage.compress' 'true'

  cat > "$TMPDIR/values-objstore-azure-secret.yaml" << VALS
storage:
  mode: sqlite
  persistence:
    enabled: $persistence
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: azure
      bucket: bifrost-logs
      existingSecret: azure-log-secret
      connectionStringKey: azure-connection
bifrost:
  auditLogs:
    objectStorage:
      type: azure
      bucket: bifrost-audit
      connectionString: env.AZURE_AUDIT_STORAGE_CONNECTION_STRING
  providerSecrets:
    azureAuditStorage:
      existingSecret: azure-audit-secret
      key: audit-connection
      envVar: AZURE_AUDIT_STORAGE_CONNECTION_STRING
VALS
  render_config "$TMPDIR/values-objstore-azure-secret.yaml"
  assert_field_value "$workload Azure logs secret reference" '.logs_store.object_storage.connection_string' '"env.BIFROST_OBJECT_STORAGE_CONNECTION_STRING"'
  assert_field_value "$workload Azure audit secret reference" '.audit_logs.object_storage.connection_string' '"env.AZURE_AUDIT_STORAGE_CONNECTION_STRING"'
  if python3 - "$TMPDIR/rendered.yaml" "$workload" << 'PY'
import sys, yaml
docs = list(yaml.safe_load_all(open(sys.argv[1])))
workloads = [doc for doc in docs if doc and doc.get("kind") == sys.argv[2]]
assert len(workloads) == 1, "expected exactly one Bifrost workload"
container = workloads[0]["spec"]["template"]["spec"]["containers"][0]
env = {item["name"]: item for item in container["env"]}
for name, secret, key in [
    ("BIFROST_OBJECT_STORAGE_CONNECTION_STRING", "azure-log-secret", "azure-connection"),
    ("AZURE_AUDIT_STORAGE_CONNECTION_STRING", "azure-audit-secret", "audit-connection"),
]:
    ref = env[name]["valueFrom"]["secretKeyRef"]
    assert ref["name"] == secret and ref["key"] == key, ref
    assert not ref.get("optional", False), "Azure connection string secret must be required"
PY
  then
    report_result "$workload Azure secret env injection" 0
  else
    report_result "$workload Azure secret env injection" 1
  fi

  # The default connection-string key must work without connectionStringKey.
  python3 - "$TMPDIR/values-objstore-azure-secret.yaml" "$TMPDIR/values-objstore-azure-secret-default.yaml" << 'PY'
import sys, yaml
values = yaml.safe_load(open(sys.argv[1]))
del values["storage"]["logsStore"]["objectStorage"]["connectionStringKey"]
yaml.safe_dump(values, open(sys.argv[2], "w"))
PY
  render_config "$TMPDIR/values-objstore-azure-secret-default.yaml"
  if python3 - "$TMPDIR/rendered.yaml" "$workload" << 'PY'
import sys, yaml
workload = next(doc for doc in yaml.safe_load_all(open(sys.argv[1])) if doc and doc.get("kind") == sys.argv[2])
env = workload["spec"]["template"]["spec"]["containers"][0]["env"]
ref = next(item for item in env if item["name"] == "BIFROST_OBJECT_STORAGE_CONNECTION_STRING")["valueFrom"]["secretKeyRef"]
assert ref["name"] == "azure-log-secret" and ref["key"] == "connection-string", ref
PY
  then
    report_result "$workload Azure default secret key" 0
  else
    report_result "$workload Azure default secret key" 1
  fi

  cat > "$TMPDIR/values-objstore-azure-identity.yaml" << VALS
storage:
  mode: sqlite
  persistence:
    enabled: $persistence
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      type: azure
      bucket:
        value: ""
        ref: env.AZURE_LOG_CONTAINER
        type: env
      endpoint:
        value: ""
        ref: env.AZURE_BLOB_ENDPOINT
        type: env
bifrost:
  auditLogs:
    objectStorage:
      type: azure
      bucket: bifrost-audit
      endpoint: https://example.blob.core.windows.net
VALS
  render_config "$TMPDIR/values-objstore-azure-identity.yaml"
  assert_field_value "$workload Azure structured container" '.logs_store.object_storage.bucket.ref' '"env.AZURE_LOG_CONTAINER"'
  assert_field_value "$workload Azure structured endpoint" '.logs_store.object_storage.endpoint.ref' '"env.AZURE_BLOB_ENDPOINT"'
  assert_field_value "$workload Azure audit identity endpoint" '.audit_logs.object_storage.endpoint' '"https://example.blob.core.windows.net"'
  if python3 - "$TMPDIR/rendered.yaml" "$TMPDIR/config.json" "$workload" << 'PY'
import json, sys, yaml
cfg = json.load(open(sys.argv[2]))
assert "connection_string" not in cfg["logs_store"]["object_storage"]
assert "connection_string" not in cfg["audit_logs"]["object_storage"]
workload = next(doc for doc in yaml.safe_load_all(open(sys.argv[1])) if doc and doc.get("kind") == sys.argv[3])
env = workload["spec"]["template"]["spec"]["containers"][0]["env"]
assert all(item["name"] != "BIFROST_OBJECT_STORAGE_CONNECTION_STRING" for item in env)
PY
  then
    report_result "$workload Azure identity omits connection string" 0
  else
    report_result "$workload Azure identity omits connection string" 1
  fi

  for reference in env vault legacy env-only vault-only legacy-only; do
    python3 - "$TMPDIR/values-objstore-azure-inline.yaml" "$TMPDIR/values-objstore-azure-reference.yaml" "$reference" << 'PY'
import sys, yaml
values = yaml.safe_load(open(sys.argv[1]))
reference = sys.argv[3].removesuffix("-only")
for storage in [values["storage"]["logsStore"]["objectStorage"], values["bifrost"]["auditLogs"]["objectStorage"]]:
    for field, name in [("bucket", "AZURE_CONTAINER"), ("connectionString", "AZURE_STORAGE_CONNECTION_STRING")]:
        if reference == "legacy":
            storage[field] = {"value": "", "env_var": name, "from_env": True}
        else:
            storage[field] = {"value": "", "ref": reference + "." + name, "type": reference}
        if sys.argv[3].endswith("-only"):
            del storage[field]["value"]
yaml.safe_dump(values, open(sys.argv[2], "w"))
PY
    render_config "$TMPDIR/values-objstore-azure-reference.yaml"
    if python3 - "$TMPDIR/config.json" "$reference" << 'PY'
import json, sys
cfg = json.load(open(sys.argv[1]))
reference = sys.argv[2].removesuffix("-only")
for path in ["logs_store", "audit_logs"]:
    storage = cfg[path]["object_storage"]
    for field, name in [("bucket", "AZURE_CONTAINER"), ("connection_string", "AZURE_STORAGE_CONNECTION_STRING")]:
        expected = {"value": "", "env_var": name, "from_env": True} if reference == "legacy" else {"value": "", "ref": reference + "." + name, "type": reference}
        if sys.argv[2].endswith("-only"):
            del expected["value"]
        assert storage[field] == expected, storage[field]
PY
    then
      report_result "$workload Azure $reference structured references" 0
    else
      report_result "$workload Azure $reference structured references" 1
    fi
  done
done

# Reject invalid Azure authentication before rendering either config path.
for target in logs audit; do
  for invalid in missing-auth both-auth empty-endpoint empty-connection empty-container secret-and-inline empty-ref empty-legacy-env inactive-legacy-env empty-object untyped-ref; do
    python3 - "$TMPDIR/values-objstore-azure-inline.yaml" "$TMPDIR/values-objstore-azure-invalid.yaml" "$target" "$invalid" << 'PY'
import sys, yaml
values = yaml.safe_load(open(sys.argv[1]))
storage = values["storage"]["logsStore"]["objectStorage"] if sys.argv[3] == "logs" else values["bifrost"]["auditLogs"]["objectStorage"]
case = sys.argv[4]
if case == "missing-auth":
    del storage["connectionString"]
elif case == "both-auth":
    storage["endpoint"] = "https://example.blob.core.windows.net"
elif case == "empty-endpoint":
    del storage["connectionString"]
    storage["endpoint"] = ""
elif case == "empty-connection":
    storage["connectionString"] = ""
elif case == "empty-container":
    storage["bucket"] = ""
elif case == "empty-object":
    storage["connectionString"] = {}
elif case == "untyped-ref":
    storage["connectionString"] = {"ref": "env.AZURE_STORAGE_CONNECTION_STRING"}
elif case == "empty-ref":
    storage["connectionString"] = {"value": "", "ref": "", "type": "env"}
elif case == "empty-legacy-env":
    storage["connectionString"] = {"value": "", "env_var": "", "from_env": True}
elif case == "inactive-legacy-env":
    storage["connectionString"] = {"value": "", "env_var": "AZURE_STORAGE_CONNECTION_STRING", "from_env": False}
elif case == "secret-and-inline":
    if sys.argv[3] == "logs":
        storage["existingSecret"] = "azure-secret"
    else:
        storage["endpoint"] = "https://example.blob.core.windows.net"
yaml.safe_dump(values, open(sys.argv[2], "w"))
PY
    if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 -f "$TMPDIR/values-objstore-azure-invalid.yaml" > "$TMPDIR/azure-invalid.yaml" 2> "$TMPDIR/azure-invalid.err"; then
      report_result "Azure $target rejects $invalid" 1
    else
      report_result "Azure $target rejects $invalid" 0
    fi
  done
done

###############################################################################
# 2.1.44 config.schema.json sync (fields added after helm v2.1.43)
###############################################################################
echo ""
echo -e "${CYAN}📋 2.1.44 config.schema.json sync${NC}"

cat > "$TMPDIR/values-2144-sync.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: postgres
  configStore:
    enabled: true
    statementTimeout: "90s"
    idleInTransactionSessionTimeout: "0"
  logsStore:
    enabled: true
    statementTimeout: "60s"
    idleInTransactionSessionTimeout: "30s"
    objectStorageExcludeRequestTypes: ["list_models"]
    captureClientIp: true
postgresql:
  enabled: true
  auth:
    password: "test-pass"
bifrost:
  encryptionKey: "test-encryption-key-1234567890ab"
  providers:
    openai:
      keys:
        - name: "openai-key"
          value: "sk-test"
          weight: 1
      ignore_provider_cost: true
  client:
    compat:
      forceReasoningOnlyModelsToResponses: false
    deleteExpiredVirtualKeys: true
    mcpServerAuthMode: "both"
    oauth2ServerConfig:
      issuerUrl: "https://bifrost.example.com"
      allowedRedirectUris: ["https://app.example.com/callback"]
  mcp:
    enabled: true
    clientConfigs:
      - name: "public-mcp"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.example.com/mcp"
        requirePublicTarget: true
  governance:
    virtualKeys:
      - id: "vk-sync"
        name: "vk-sync"
        expires_at: "2026-12-31T23:59:59Z"
        delete_after_expire: false
        disable_content_logging: true
        business_unit_id: "bu-1"
        metadata:
          cost_center: "cc-42"
      - id: "vk-sync-empty"
        name: "vk-sync-empty"
        metadata: {}
  plugins:
    semanticCache:
      enabled: true
      config:
        dimension: 1
        cache_tool_call_responses: true
    datadog:
      enabled: true
      config:
        agent_addr: "dd-agent:8126"
        otel_llmobs_conversion: "inherit"
        llmobs_gateway_mode: true
  scim:
    enabled: true
    provider: "generic"
    config:
      issuerUrl: "https://idp.example.com"
      clientId: "bifrost"
      displayName: "Acme SSO"
VALS

render_config "$TMPDIR/values-2144-sync.yaml"
assert_field_value 'config_store.config.statement_timeout' '.config_store.config.statement_timeout' '"90s"'
assert_field_value 'config_store.config.idle_in_transaction_session_timeout ("0")' '.config_store.config.idle_in_transaction_session_timeout' '"0"'
assert_field_value 'logs_store.config.statement_timeout' '.logs_store.config.statement_timeout' '"60s"'
assert_field_value 'logs_store.config.idle_in_transaction_session_timeout' '.logs_store.config.idle_in_transaction_session_timeout' '"30s"'
assert_field_value 'logs_store.object_storage_exclude_request_types' '.logs_store.object_storage_exclude_request_types' '["list_models"]'
assert_field_value 'logs_store.capture_client_ip' '.logs_store.capture_client_ip' 'true'
assert_field_value 'providers.openai.ignore_provider_cost' '.providers.openai.ignore_provider_cost' 'true'
assert_field_value 'client.compat.force_reasoning_only_models_to_responses' '.client.compat.force_reasoning_only_models_to_responses' 'false'
assert_field_value 'client.delete_expired_virtual_keys' '.client.delete_expired_virtual_keys' 'true'
assert_field_value 'client.oauth2_server_config.allowed_redirect_uris' '.client.oauth2_server_config.allowed_redirect_uris' '["https://app.example.com/callback"]'
assert_field_value 'mcp.client_configs[0].require_public_target' '.mcp.client_configs.[0].require_public_target' 'true'
assert_field_value 'governance.virtual_keys[0].delete_after_expire' '.governance.virtual_keys.[0].delete_after_expire' 'false'
assert_field_value 'governance.virtual_keys[0].disable_content_logging' '.governance.virtual_keys.[0].disable_content_logging' 'true'
assert_field_value 'governance.virtual_keys[0].business_unit_id' '.governance.virtual_keys.[0].business_unit_id' '"bu-1"'
assert_field_value 'governance.virtual_keys[0].metadata.cost_center' '.governance.virtual_keys.[0].metadata.cost_center' '"cc-42"'
# An explicitly empty map must survive: config sync leaves metadata alone when the
# field is absent, so dropping it would silently keep whatever was stored before.
assert_field_value 'governance.virtual_keys[1].metadata ({} kept)' '.governance.virtual_keys.[1].metadata' '{}'
assert_field_value 'plugins: semantic_cache cache_tool_call_responses' '.plugins.[0].config.cache_tool_call_responses' 'true'
assert_field_value 'plugins: datadog otel_llmobs_conversion' '.plugins.[1].config.otel_llmobs_conversion' '"inherit"'
assert_field_value 'plugins: datadog llmobs_gateway_mode' '.plugins.[1].config.llmobs_gateway_mode' 'true'
assert_field_value 'scim_config.config.displayName (generic)' '.scim_config.config.displayName' '"Acme SSO"'

# config.schema.json makes delete_after_expire depend on expires_at; the values schema must refuse it too.
if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
     --set 'bifrost.governance.virtualKeys[0].id=vk-no-expiry' \
     --set 'bifrost.governance.virtualKeys[0].name=vk-no-expiry' \
     --set 'bifrost.governance.virtualKeys[0].delete_after_expire=true' \
     > "$TMPDIR/render-err.txt" 2>&1; then
  report_result 'governance.virtual_keys[].delete_after_expire without expires_at is rejected' 1
  echo -e "${YELLOW}    render succeeded; expected the values schema to require expires_at${NC}"
elif grep -q "expires_at" "$TMPDIR/render-err.txt"; then
  report_result 'governance.virtual_keys[].delete_after_expire without expires_at is rejected' 0
else
  report_result 'governance.virtual_keys[].delete_after_expire without expires_at is rejected' 1
  head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
fi

# config.schema.json allows a virtual key at most one owner; the values schema must refuse a pair.
for pair in "team_id customer_id" "team_id business_unit_id" "customer_id business_unit_id"; do
  set -- $pair
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
       --set 'bifrost.governance.virtualKeys[0].id=vk-two-owners' \
       --set 'bifrost.governance.virtualKeys[0].name=vk-two-owners' \
       --set "bifrost.governance.virtualKeys[0].$1=owner-a" \
       --set "bifrost.governance.virtualKeys[0].$2=owner-b" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "governance.virtual_keys[] with both $1 and $2 is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject two owners${NC}"
  else
    report_result "governance.virtual_keys[] with both $1 and $2 is rejected" 0
  fi
done
if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
     --set 'bifrost.governance.virtualKeys[0].id=vk-one-owner' \
     --set 'bifrost.governance.virtualKeys[0].name=vk-one-owner' \
     --set 'bifrost.governance.virtualKeys[0].business_unit_id=bu-1' \
     > "$TMPDIR/render-err.txt" 2>&1; then
  report_result 'governance.virtual_keys[] with a single owner renders' 0
else
  report_result 'governance.virtual_keys[] with a single owner renders' 1
  head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
fi

###############################################################################
# Summary
###############################################################################
# client.oauth2_server_config: the bare "*" wildcard and disable_vk_identity reach config.json,
# and the values schema refuses the partial wildcards Bifrost rejects at startup.
cat > "$TMPDIR/values-oauth2-redirects.yaml" <<'VALS'
bifrost:
  encryptionKey: "test-encryption-key-1234567890ab"
  client:
    mcpServerAuthMode: "oauth"
    oauth2ServerConfig:
      issuerUrl: "https://bifrost.example.com"
      disableVkIdentity: true
      allowedRedirectUris:
        - "*"
        - "https://www.cursor.com/agents/mcp/oauth/callback"
VALS

render_config "$TMPDIR/values-oauth2-redirects.yaml"
assert_field_value 'client.oauth2_server_config.allowed_redirect_uris ("*" kept)' '.client.oauth2_server_config.allowed_redirect_uris' '["*", "https://www.cursor.com/agents/mcp/oauth/callback"]'
assert_field_value 'client.oauth2_server_config.disable_vk_identity' '.client.oauth2_server_config.disable_vk_identity' 'true'

for uri in 'https://*.example.com/callback' 'https://app.example.com/*' '**'; do
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
       --set bifrost.encryptionKey=test-encryption-key-1234567890ab \
       --set bifrost.client.mcpServerAuthMode=both \
       --set bifrost.client.oauth2ServerConfig.issuerUrl=https://bifrost.example.com \
       --set-json "bifrost.client.oauth2ServerConfig.allowedRedirectUris=[\"$uri\"]" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "client.oauth2_server_config.allowed_redirect_uris partial wildcard $uri is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject a partial wildcard${NC}"
  elif grep -q "allowedRedirectUris" "$TMPDIR/render-err.txt"; then
    report_result "client.oauth2_server_config.allowed_redirect_uris partial wildcard $uri is rejected" 0
  else
    report_result "client.oauth2_server_config.allowed_redirect_uris partial wildcard $uri is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# mcp.client_configs[].oauth_config: resource and use_client_metadata_document render when set and
# are absent when omitted; the values schema refuses wrong types and clientId together with
# useClientMetadataDocument, which Bifrost would only refuse once an admin starts the OAuth flow.
###############################################################################
echo ""
echo -e "${CYAN}📋 MCP client OAuth config${NC}"

cat > "$TMPDIR/values-mcp-oauth.yaml" <<'VALS'
bifrost:
  encryptionKey: "test-encryption-key-1234567890ab"
  mcp:
    enabled: true
    clientConfigs:
      - name: "linear"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.linear.app/mcp"
        authType: "oauth"
        oauthConfig:
          resource: "https://mcp.linear.app/mcp"
          useClientMetadataDocument: true
      - name: "notion"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.notion.com/mcp"
        authType: "oauth"
        oauthConfig:
          scopes: ["read"]
VALS

render_config "$TMPDIR/values-mcp-oauth.yaml"
assert_field_value 'mcp.client_configs[].oauth_config.resource' '.mcp.client_configs.[0].oauth_config.resource' '"https://mcp.linear.app/mcp"'
assert_field_value 'mcp.client_configs[].oauth_config.use_client_metadata_document' '.mcp.client_configs.[0].oauth_config.use_client_metadata_document' 'true'
absent=$(python3 -c "
import json
o = json.load(open('$TMPDIR/config.json'))['mcp']['client_configs'][1].get('oauth_config', {})
print(','.join(k for k in ('resource', 'use_client_metadata_document') if k in o))
" 2>/dev/null)
report_result "mcp.client_configs[].oauth_config omits resource and use_client_metadata_document when unset" "$([ -z "$absent" ] && echo 0 || echo 1)"

mcp_oauth_client='{"name":"linear","connectionType":"http","httpConfig":{"url":"https://mcp.linear.app/mcp"},"authType":"oauth","oauthConfig":'
for case in 'useClientMetadataDocument "yes"|{"useClientMetadataDocument":"yes"}' 'resource 42|{"resource":42}' 'clientId with useClientMetadataDocument|{"clientId":"c1","useClientMetadataDocument":true}'; do
  name=${case%%|*}
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
       --set bifrost.encryptionKey=test-encryption-key-1234567890ab \
       --set bifrost.mcp.enabled=true \
       --set-json "bifrost.mcp.clientConfigs=[${mcp_oauth_client}${case#*|}}]" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "mcp.client_configs[].oauth_config $name is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject it${NC}"
  elif grep -q "oauthConfig" "$TMPDIR/render-err.txt"; then
    report_result "mcp.client_configs[].oauth_config $name is rejected" 0
  else
    report_result "mcp.client_configs[].oauth_config $name is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# mcp.client_configs[].per_user_discovery renders when set and is absent when omitted. It is
# refused without a per-user auth type and on openapi clients, and SSE/STDIO clients (and websocket,
# which renders as sse) are refused
# per-user auth types, which Bifrost would otherwise only skip at startup.
###############################################################################
echo ""
echo -e "${CYAN}📋 MCP per-user discovery${NC}"

cat > "$TMPDIR/values-mcp-pud.yaml" <<'VALS'
bifrost:
  encryptionKey: "test-encryption-key-1234567890ab"
  mcp:
    enabled: true
    clientConfigs:
      - name: "per-user"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.example.com/mcp"
        authType: "per_user_oauth"
        perUserDiscovery: true
      - name: "shared"
        connectionType: "http"
        httpConfig:
          url: "https://mcp.example.com/shared"
        authType: "headers"
VALS

render_config "$TMPDIR/values-mcp-pud.yaml"
assert_field_value 'mcp.client_configs[].per_user_discovery' '.mcp.client_configs.[0].per_user_discovery' 'true'
absent=$(python3 -c "
import json
print('per_user_discovery' in json.load(open('$TMPDIR/config.json'))['mcp']['client_configs'][1])
" 2>/dev/null)
report_result "mcp.client_configs[].per_user_discovery omitted when unset" "$([ "$absent" = "False" ] && echo 0 || echo 1)"

for case in \
  'perUserDiscovery with headers auth|authType|{"name":"c","connectionType":"http","httpConfig":{"url":"https://mcp.example.com/mcp"},"authType":"headers","perUserDiscovery":true}' \
  'perUserDiscovery on openapi|connectionType|{"name":"c","connectionType":"openapi","openapiConfig":{"specUrl":"https://api.example.com/openapi.json"},"authType":"per_user_headers","perUserHeaderKeys":["Authorization"],"perUserDiscovery":true}' \
  'per_user_oauth on sse|authType|{"name":"c","connectionType":"sse","connectionString":"https://mcp.example.com/sse","authType":"per_user_oauth"}' \
  'per_user_oauth on websocket (rendered as sse)|authType|{"name":"c","connectionType":"websocket","websocketConfig":{"url":"wss://mcp.example.com/ws"},"authType":"per_user_oauth"}' \
  'per_user_headers on stdio|authType|{"name":"c","connectionType":"stdio","stdioConfig":{"command":"npx"},"authType":"per_user_headers","perUserHeaderKeys":["Authorization"]}'; do
  # Each case is name|field the error must name|client JSON, so a fixture that fails for an
  # unrelated reason (a missing URL, a typo) cannot pass as the rule under test.
  name=${case%%|*}
  rest=${case#*|}
  expected=${rest%%|*}
  client=${rest#*|}
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
       --set bifrost.encryptionKey=test-encryption-key-1234567890ab \
       --set bifrost.mcp.enabled=true \
       --set-json "bifrost.mcp.clientConfigs=[${client}]" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "mcp.client_configs[] $name is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the chart to reject it${NC}"
  elif grep -q -- "$expected" "$TMPDIR/render-err.txt"; then
    report_result "mcp.client_configs[] $name is rejected" 0
  else
    report_result "mcp.client_configs[] $name is rejected" 1
    echo -e "${YELLOW}    rejected for another reason; expected an error naming $expected:${NC}"
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# access_profiles[].auto_rotation_interval / next_rotation_at: string and integer forms render
# unchanged, and next_rotation_at is refused unless the interval is enabled.
###############################################################################
echo ""
echo -e "${CYAN}📋 Access profile auto rotation${NC}"

cat > "$TMPDIR/values-ap-rotation.yaml" <<'VALS'
bifrost:
  accessProfiles:
    - name: "days"
      auto_rotation_interval: "30d"
    - name: "duration"
      auto_rotation_interval: "1h30m"
    - name: "nanoseconds"
      auto_rotation_interval: 2592000000000000
    - name: "disabled-zero"
      auto_rotation_interval: 0
    - name: "disabled-empty"
      auto_rotation_interval: ""
    - name: "first-run"
      auto_rotation_interval: "7d"
      next_rotation_at: "2026-11-01T00:00:00Z"
VALS

render_config "$TMPDIR/values-ap-rotation.yaml"
assert_field_value 'access_profiles auto_rotation_interval day string' '.access_profiles.[0].auto_rotation_interval' '"30d"'
assert_field_value 'access_profiles auto_rotation_interval duration string' '.access_profiles.[1].auto_rotation_interval' '"1h30m"'
assert_field_value 'access_profiles auto_rotation_interval integer ns (no exponent)' '.access_profiles.[2].auto_rotation_interval' '2592000000000000'
assert_field_value 'access_profiles auto_rotation_interval 0' '.access_profiles.[3].auto_rotation_interval' '0'
assert_field_value 'access_profiles auto_rotation_interval ""' '.access_profiles.[4].auto_rotation_interval' '""'
assert_field_value 'access_profiles next_rotation_at' '.access_profiles.[5].next_rotation_at' '"2026-11-01T00:00:00Z"'

for bad in '"next_rotation_at":"2026-11-01T00:00:00Z"' \
           '"next_rotation_at":"2026-11-01T00:00:00Z","auto_rotation_interval":0' \
           '"next_rotation_at":"2026-11-01T00:00:00Z","auto_rotation_interval":""' \
           '"next_rotation_at":"2026-11-01T00:00:00Z","auto_rotation_interval":"0s"' \
           '"auto_rotation_interval":true' '"auto_rotation_interval":-1'; do
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 \
       --set-json "bifrost.accessProfiles=[{\"name\":\"p\",$bad}]" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "access_profiles {$bad} is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject it${NC}"
  elif grep -q "accessProfiles/0" "$TMPDIR/render-err.txt"; then
    report_result "access_profiles {$bad} is rejected" 0
  else
    report_result "access_profiles {$bad} is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# 2.1.46 Warp (bifrost.warp -> warp)
###############################################################################
echo ""
echo -e "${CYAN}📋 2.1.46 Warp${NC}"

cat > "$TMPDIR/values-warp.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  featureFlags:
    warp:
      enabled: true
  warp:
    enabled: true
    provider: "openai"
    model: "gpt-4o-mini"
    apiKeyId: "openai-key-1"
    virtualKeyId: "vk-warp"
    additionalModels:
      - provider: "anthropic"
        model: "claude-3-5-haiku"
        apiKeyId: "anthropic-key-1"
      - provider: "openai"
        model: "gpt-4.1-nano"
    maxIterations: 12
    requestTimeoutSeconds: 90
    historyRetentionDays: 14
    systemPromptSuffix: "Teams are named after rivers."
    temperature: 0.3
    reasoningEffort: "medium"
    embeddingProvider: "openai"
    embeddingModel: "text-embedding-3-small"
    embeddingApiKeyId: "openai-embed-key"
    embeddingDimension: 1536
    logVectorStoreNamespace: "WarpLogsV2"
    semanticSearchThreshold: 0.6
    semanticSearchLimit: 20
    topicDiscoveryMinRequests: 250
VALS
render_config "$TMPDIR/values-warp.yaml"
assert_field_value 'feature_flags.flags.warp.enabled' '.feature_flags.flags.warp.enabled' 'true'
assert_field_value 'warp.enabled' '.warp.enabled' 'true'
assert_field_value 'warp.provider' '.warp.provider' '"openai"'
assert_field_value 'warp.model' '.warp.model' '"gpt-4o-mini"'
assert_field_value 'warp.api_key_id' '.warp.api_key_id' '"openai-key-1"'
assert_field_value 'warp.virtual_key_id' '.warp.virtual_key_id' '"vk-warp"'
assert_field_value 'warp.additional_models[0] (with api_key_id)' '.warp.additional_models.[0]' '{"api_key_id": "anthropic-key-1", "model": "claude-3-5-haiku", "provider": "anthropic"}'
assert_field_value 'warp.additional_models[1] (no api_key_id)' '.warp.additional_models.[1]' '{"model": "gpt-4.1-nano", "provider": "openai"}'
assert_field_value 'warp.max_iterations' '.warp.max_iterations' '12'
assert_field_value 'warp.request_timeout_seconds' '.warp.request_timeout_seconds' '90'
assert_field_value 'warp.history_retention_days' '.warp.history_retention_days' '14'
assert_field_value 'warp.system_prompt_suffix' '.warp.system_prompt_suffix' '"Teams are named after rivers."'
assert_field_value 'warp.temperature' '.warp.temperature' '0.3'
assert_field_value 'warp.reasoning_effort' '.warp.reasoning_effort' '"medium"'
assert_field_value 'warp.embedding_provider' '.warp.embedding_provider' '"openai"'
assert_field_value 'warp.embedding_model' '.warp.embedding_model' '"text-embedding-3-small"'
assert_field_value 'warp.embedding_api_key_id' '.warp.embedding_api_key_id' '"openai-embed-key"'
assert_field_value 'warp.embedding_dimension' '.warp.embedding_dimension' '1536'
assert_field_value 'warp.log_vector_store_namespace' '.warp.log_vector_store_namespace' '"WarpLogsV2"'
assert_field_value 'warp.semantic_search_threshold' '.warp.semantic_search_threshold' '0.6'
assert_field_value 'warp.semantic_search_limit' '.warp.semantic_search_limit' '20'
assert_field_value 'warp.topic_discovery_min_requests' '.warp.topic_discovery_min_requests' '250'

# Explicit false, 0, [] and "" must reach config.json: Warp keeps the stored value for an
# omitted embedding, search or topic field (and 0 means the default or a reset), so a value
# the chart dropped would silently leave the old setting in force.
cat > "$TMPDIR/values-warp-zero.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  warp:
    enabled: false
    virtualKeyId: ""
    additionalModels: []
    maxIterations: 0
    requestTimeoutSeconds: 0
    historyRetentionDays: 0
    temperature: 0
    embeddingProvider: ""
    embeddingModel: ""
    embeddingApiKeyId: ""
    embeddingDimension: 0
    logVectorStoreNamespace: ""
    semanticSearchThreshold: 0
    semanticSearchLimit: 0
    topicDiscoveryMinRequests: 0
VALS
render_config "$TMPDIR/values-warp-zero.yaml"
assert_field_value 'warp.enabled false kept' '.warp.enabled' 'false'
assert_field_value 'warp.virtual_key_id "" kept' '.warp.virtual_key_id' '""'
assert_field_value 'warp.additional_models [] kept' '.warp.additional_models' '[]'
assert_field_value 'warp.max_iterations 0 kept' '.warp.max_iterations' '0'
assert_field_value 'warp.request_timeout_seconds 0 kept' '.warp.request_timeout_seconds' '0'
assert_field_value 'warp.history_retention_days 0 kept' '.warp.history_retention_days' '0'
assert_field_value 'warp.temperature 0 kept' '.warp.temperature' '0'
assert_field_value 'warp.embedding_provider "" kept' '.warp.embedding_provider' '""'
assert_field_value 'warp.embedding_model "" kept' '.warp.embedding_model' '""'
assert_field_value 'warp.embedding_api_key_id "" kept' '.warp.embedding_api_key_id' '""'
assert_field_value 'warp.embedding_dimension 0 kept' '.warp.embedding_dimension' '0'
assert_field_value 'warp.log_vector_store_namespace "" kept' '.warp.log_vector_store_namespace' '""'
assert_field_value 'warp.semantic_search_threshold 0 kept' '.warp.semantic_search_threshold' '0'
assert_field_value 'warp.semantic_search_limit 0 kept' '.warp.semantic_search_limit' '0'
assert_field_value 'warp.topic_discovery_min_requests 0 kept' '.warp.topic_discovery_min_requests' '0'

# Unset, the chart renders no warp block, so Warp stays managed from the dashboard.
cat > "$TMPDIR/values-warp-unset.yaml" << 'VALS'
image:
  tag: v1.0.0
VALS
render_config "$TMPDIR/values-warp-unset.yaml"
if python3 -c "import json, sys; sys.exit(0 if 'warp' not in json.load(open('$TMPDIR/config.json')) else 1)"; then
  report_result 'warp omitted when bifrost.warp is unset' 0
else
  report_result 'warp omitted when bifrost.warp is unset' 1
  echo -e "${YELLOW}    config.json carries a warp block nobody configured${NC}"
fi

# The values schema refuses what config.schema.json refuses.
for bad in 'enabled=true,bifrost.warp.provider=openai' 'maxIterations=1' 'reasoningEffort=extreme' 'baseUrl=http://warp'; do
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 --set "bifrost.warp.$bad" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "warp {$bad} is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject it${NC}"
  elif grep -q "warp" "$TMPDIR/render-err.txt"; then
    report_result "warp {$bad} is rejected" 0
  else
    report_result "warp {$bad} is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# 2.1.49 config.schema.json sync: usage estimation tokenizers, datasheet overrides,
# Baseten (alias deployment_url, semantic cache provider)
###############################################################################
echo ""
echo -e "${CYAN}📋 2.1.49 config.schema.json sync${NC}"

cat > "$TMPDIR/values-2149.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  client:
    usageEstimationTokenizers: ["anthropic", "llama3"]
  providers:
    baseten:
      keys:
        - name: "baseten-key"
          value: "env.BASETEN_API_KEY"
          aliases:
            my-llama:
              model_id: "not-required"
              deployment_url: "https://model-abc.api.baseten.co/environments/production/sync/v1"
  datasheetOverrides:
    - provider: "openai"
      model: "gpt-4o"
      mode: "chat"
      pricing_patch:
        input_cost_per_token: 0.0000022
        max_output_tokens: null
      params_patch:
        supports_reasoning: false
    - provider: "openai"
      model: "ft:gpt-4o-mini:acme:support"
      mode: "chat"
      is_custom: true
VALS
render_config "$TMPDIR/values-2149.yaml"
assert_field_value 'client.usage_estimation_tokenizers' '.client.usage_estimation_tokenizers' '["anthropic", "llama3"]'
assert_field_value 'providers.baseten alias deployment_url' '.providers.baseten.keys.[0].aliases.my-llama.deployment_url' '"https://model-abc.api.baseten.co/environments/production/sync/v1"'
assert_field_value 'datasheet_overrides[0].pricing_patch (null kept for merge patch)' '.datasheet_overrides.[0].pricing_patch' '{"input_cost_per_token": 2.2e-06, "max_output_tokens": None}'
assert_field_value 'datasheet_overrides[0].params_patch' '.datasheet_overrides.[0].params_patch' '{"supports_reasoning": False}'
assert_field_value 'datasheet_overrides[1].is_custom' '.datasheet_overrides.[1].is_custom' 'true'

# An explicit [] must render: with config.json as the source of truth it removes stored
# overrides. Omitted, the key stays out of config.json and stored overrides are left alone.
cat > "$TMPDIR/values-2149-empty.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  datasheetOverrides: []
VALS
render_config "$TMPDIR/values-2149-empty.yaml"
assert_field_value 'datasheet_overrides [] kept' '.datasheet_overrides' '[]'
render_config "$TMPDIR/values-warp-unset.yaml"
if python3 -c "import json, sys; c = json.load(open('$TMPDIR/config.json')); sys.exit(0 if 'datasheet_overrides' not in c and 'usage_estimation_tokenizers' not in c.get('client', {}) else 1)"; then
  report_result 'datasheet_overrides and usage_estimation_tokenizers omitted when unset' 0
else
  report_result 'datasheet_overrides and usage_estimation_tokenizers omitted when unset' 1
fi

if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 --set bifrost.plugins.semanticCache.enabled=true \
     --set bifrost.plugins.semanticCache.config.provider=baseten > "$TMPDIR/render-err.txt" 2>&1; then
  report_result 'semanticCache provider baseten is accepted' 0
else
  report_result 'semanticCache provider baseten is accepted' 1
  head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
fi

# The values schema refuses what config.schema.json refuses.
for bad in 'bifrost.client.usageEstimationTokenizers=["gpt2"]' \
           'bifrost.datasheetOverrides=[{"provider":"openai"}]' \
           'bifrost.datasheetOverrides=[{"provider":"openai","model":"x","is_custom":true}]' \
           'bifrost.datasheetOverrides=[{"provider":"openai","model":"x","params_patch":{"provider":"y"}}]'; do
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 --set-json "$bad" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "{$bad} is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject it${NC}"
  elif grep -q "values don't meet the specifications" "$TMPDIR/render-err.txt"; then
    report_result "{$bad} is rejected" 0
  else
    report_result "{$bad} is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# Bifrost MCP: client.bifrost_url, client.bifrost_mcp_allow_writes,
# client.mcp_openapi_max_spec_mb, framework.pricing.openapi_url
###############################################################################
echo ""
echo -e "${CYAN}📋 Bifrost MCP${NC}"

cat > "$TMPDIR/values-bifrost-mcp.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  client:
    bifrostUrl: "https://bifrost.example.com/bifrost"
    bifrostMcpAllowWrites: true
    mcpOpenapiMaxSpecMb: 64
  framework:
    pricing:
      openapiUrl: "openapi.json"
VALS
render_config "$TMPDIR/values-bifrost-mcp.yaml"
assert_field_value 'client.bifrost_url' '.client.bifrost_url' '"https://bifrost.example.com/bifrost"'
assert_field_value 'client.bifrost_mcp_allow_writes' '.client.bifrost_mcp_allow_writes' 'true'
assert_field_value 'client.mcp_openapi_max_spec_mb' '.client.mcp_openapi_max_spec_mb' '64'
assert_field_value 'framework.pricing.openapi_url' '.framework.pricing.openapi_url' '"openapi.json"'

# Explicit false, 0 and "" must reach config.json: the default writes switch is true,
# 0 is the 32 MiB default and "" picks the build's spec, while an omitted key keeps the
# stored value. bifrostUrl also takes a secret reference.
cat > "$TMPDIR/values-bifrost-mcp-zero.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  client:
    bifrostUrl:
      type: "env"
      env_var: "BIFROST_PUBLIC_URL"
    bifrostMcpAllowWrites: false
    mcpOpenapiMaxSpecMb: 0
  framework:
    pricing:
      openapiUrl: ""
VALS
render_config "$TMPDIR/values-bifrost-mcp-zero.yaml"
assert_field_value 'client.bifrost_url secret reference kept' '.client.bifrost_url' '{"env_var": "BIFROST_PUBLIC_URL", "type": "env"}'
assert_field_value 'client.bifrost_mcp_allow_writes false kept' '.client.bifrost_mcp_allow_writes' 'false'
assert_field_value 'client.mcp_openapi_max_spec_mb 0 kept' '.client.mcp_openapi_max_spec_mb' '0'
assert_field_value 'framework.pricing.openapi_url "" kept' '.framework.pricing.openapi_url' '""'

# Unset, none of the keys render, so values stored from the dashboard stay in force.
render_config "$TMPDIR/values-warp-unset.yaml"
if python3 -c "
import json, sys
c = json.load(open('$TMPDIR/config.json'))
client = c.get('client', {})
pricing = c.get('framework', {}).get('pricing', {})
present = [k for k in ('bifrost_url', 'bifrost_mcp_allow_writes', 'mcp_openapi_max_spec_mb') if k in client]
present += ['framework.pricing.openapi_url'] if 'openapi_url' in pricing else []
print(', '.join(present))
sys.exit(1 if present else 0)
" > "$TMPDIR/present.txt"; then
  report_result 'Bifrost MCP keys omitted when unset' 0
else
  report_result 'Bifrost MCP keys omitted when unset' 1
  echo -e "${YELLOW}    rendered without being set: $(cat "$TMPDIR/present.txt")${NC}"
fi

# The values schema refuses what config.schema.json refuses.
for bad in 'bifrost.client.mcpOpenapiMaxSpecMb=300'; do
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 --set-json "$bad" \
       > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "{$bad} is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the values schema to reject it${NC}"
  elif grep -q "values don't meet the specifications" "$TMPDIR/render-err.txt"; then
    report_result "{$bad} is rejected" 0
  else
    report_result "{$bad} is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

###############################################################################
# 2.1.53 config.schema.json sync: Warp virtual key, object storage peers
###############################################################################
echo ""
echo -e "${CYAN}📋 2.1.53 config.schema.json sync${NC}"

# Without virtualKeyId the warp block carries no virtual_key_id, so the stored key is kept.
cat > "$TMPDIR/values-warp-no-vk.yaml" << 'VALS'
image:
  tag: v1.0.0
bifrost:
  warp:
    enabled: false
VALS
render_config "$TMPDIR/values-warp-no-vk.yaml"
if python3 -c "import json, sys; sys.exit(0 if 'virtual_key_id' not in json.load(open('$TMPDIR/config.json'))['warp'] else 1)"; then
  report_result 'warp.virtual_key_id omitted when virtualKeyId is unset' 0
else
  report_result 'warp.virtual_key_id omitted when virtualKeyId is unset' 1
  echo -e "${YELLOW}    an unset virtualKeyId must not clear the stored key${NC}"
fi

# Peers render next to the store, whose id names it on the log rows it holds.
cat > "$TMPDIR/values-objstore-peers.yaml" << 'VALS'
image:
  tag: v1.0.0
storage:
  mode: sqlite
  configStore:
    enabled: true
  logsStore:
    enabled: true
    objectStorage:
      enabled: true
      id: "us-east-1"
      type: s3
      bucket: "bifrost-logs-us"
      region: "us-east-1"
    objectStoragePeers:
      - id: "eu-west-1"
        type: s3
        bucket: "bifrost-logs-eu"
        region: "eu-west-1"
        role_arn: "arn:aws:iam::123:role/bifrost-logs-eu"
VALS
render_config "$TMPDIR/values-objstore-peers.yaml"
assert_field_value 'logs_store.object_storage.id' '.logs_store.object_storage.id' '"us-east-1"'
assert_field_value 'logs_store.object_storage_peers[0]' '.logs_store.object_storage_peers.[0]' '{"bucket": "bifrost-logs-eu", "id": "eu-west-1", "region": "eu-west-1", "role_arn": "arn:aws:iam::123:role/bifrost-logs-eu", "type": "s3"}'

# Peers are refused without an enabled store that has an id, rather than rendered unusable.
grep -v 'id: "us-east-1"' "$TMPDIR/values-objstore-peers.yaml" > "$TMPDIR/values-objstore-peers-no-id.yaml"
for case in 'no store id:storage.logsStore.objectStorage.enabled=true' 'store disabled:storage.logsStore.objectStorage.enabled=false'; do
  name=${case%%:*}
  values="$TMPDIR/values-objstore-peers.yaml"
  if [ "$name" = "no store id" ]; then values="$TMPDIR/values-objstore-peers-no-id.yaml"; fi
  if helm template bifrost "$CHART_DIR" --set image.tag=v1.0.0 -f "$values" \
       --set "${case#*:}" > "$TMPDIR/render-err.txt" 2>&1; then
    report_result "objectStoragePeers with $name is rejected" 1
    echo -e "${YELLOW}    render succeeded; expected the chart to refuse peers${NC}"
  elif grep -q "objectStoragePeers" "$TMPDIR/render-err.txt"; then
    report_result "objectStoragePeers with $name is rejected" 0
  else
    report_result "objectStoragePeers with $name is rejected" 1
    head -5 "$TMPDIR/render-err.txt" | sed 's/^/      /'
  fi
done

echo ""
echo "======================================================================"
echo "🏁 Config JSON Field Validation Complete!"
echo "======================================================================"
echo -e "${GREEN}Passed: $TESTS_PASSED${NC}"
echo -e "${RED}Failed: $TESTS_FAILED${NC}"
echo ""

if [ "$TESTS_FAILED" -gt 0 ]; then
  echo -e "${RED}❌ Some field validations failed. Please review the output above.${NC}"
  exit 1
else
  echo -e "${GREEN}✅ All config.json field validations passed!${NC}"
  exit 0
fi
