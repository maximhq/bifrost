#!/usr/bin/env bash
set -uo pipefail

# Tests setup-vllm-runpod.sh and teardown-vllm-runpod.sh, which create and delete the
# test-vllm job's GPU pods through RunPod's GraphQL API. A fake `curl` on PATH answers
# GraphQL calls from a queue of canned responses and fails every readiness probe, so
# this runs offline and never creates a pod.
#
# Usage: ./setup-vllm-runpod.test.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
KEY="rp-test-key-do-not-leak"

fixture_failed() { echo "FAILED: could not set up the fake $1" >&2; exit 1; }
mkdir -p "$WORK/bin" || fixture_failed "bin directory"
# GraphQL calls pop the next response from $WORK/responses (one JSON document per
# line) and record argv, the -K config and the request body. Anything else is the
# readiness probe, which always fails.
cat > "$WORK/bin/curl" <<EOF || fixture_failed curl
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$WORK/argv.log"
config="" url=""
while [ \$# -gt 0 ]; do
  case "\$1" in
    -K) config="\$2"; shift 2 ;;
    -H|-o|-w|--max-time|--data-binary|-d) shift 2 ;;
    -*) shift ;;
    *) url="\$1"; shift ;;
  esac
done
case "\$url" in
  */graphql)
    [ -n "\$config" ] && cat "\$config" >> "$WORK/config.log"
    jq -c . >> "$WORK/requests.log"
    head -n 1 "$WORK/responses"
    tail -n +2 "$WORK/responses" > "$WORK/responses.next"; mv "$WORK/responses.next" "$WORK/responses"
    ;;
  */raw/*/*.json)
    # A model file at a revision, followed by its HTTP status on the last line (the
    # script asks for it with -w): \$WORK/hf-<file> when present, {} for config.json,
    # 404 for any other file.
    printf '%s\n' "\$url" >> "$WORK/hf.log"
    name="\${url##*/}"
    if [ -f "$WORK/hf-\$name" ]; then cat "$WORK/hf-\$name"; printf '\n200'
    elif [ "\$name" = config.json ]; then printf '{}\n200'
    else printf 'Entry not found\n404'; fi
    ;;
  *) exit 22 ;;
esac
EOF
# setup-vllm-runpod.sh computes the backstop with GNU date -d; pin it so this also runs on macOS.
cat > "$WORK/bin/date" <<'EOF' || fixture_failed date
#!/usr/bin/env bash
for arg in "$@"; do [ "$arg" = "-d" ] && { echo "2026-11-26T12:00:00Z"; exit 0; }; done
exec /bin/date "$@"
EOF
chmod +x "$WORK/bin/curl" "$WORK/bin/date" || fixture_failed "executables (chmod)"
for tool in curl date; do
  [ "$(PATH="$WORK/bin:$PATH" command -v "$tool")" = "$WORK/bin/$tool" ] || fixture_failed "$tool (not first on PATH)"
done

fail=0
check() {
  if eval "$2"; then echo "  ok - $1"; else echo "  FAIL - $1"; fail=1; fi
}

# Resets the fake API with the given responses and runs a script; sets $OUT and $RC.
# Inherited RUNPOD_* / VLLM_* settings are cleared first so only the case's own overrides apply.
run() {
  local script="$1"; shift
  : > "$WORK/argv.log"; : > "$WORK/config.log"; : > "$WORK/requests.log"; : > "$WORK/github_env"; : > "$WORK/hf.log"
  printf '%s\n' "${RESPONSES[@]}" > "$WORK/responses"
  local unset_args=() name
  for name in $(compgen -e | grep -E '^(RUNPOD_|VLLM_)'); do unset_args+=(-u "$name"); done
  OUT="$(env ${unset_args[@]+"${unset_args[@]}"} PATH="$WORK/bin:$PATH" RUNPOD_API_KEY="$KEY" GITHUB_ENV="$WORK/github_env" GITHUB_RUN_ID=42 \
    VLLM_READY_TIMEOUT_SECONDS=0 VLLM_CREATE_RETRY_SECONDS=0 "$@" bash "$SCRIPT_DIR/$script" 2>&1)"
  RC=$?
}
request() { sed -n "${1}p" "$WORK/requests.log"; }

echo "setup: both pods created, backstop and pod shape sent"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default","costPerHr":0.4}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning","costPerHr":0.4}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" RUNPOD_REASONING_NETWORK_VOLUME_ID=vol-r
check "both pod ids reach GITHUB_ENV for teardown" 'grep -qx "RUNPOD_POD_ID=pod-default" "$WORK/github_env" && grep -qx "RUNPOD_REASONING_POD_ID=pod-reasoning" "$WORK/github_env"'
check "fails at readiness, after recording the ids" '[ "$RC" -ne 0 ] && grep -q "Timed out waiting for the default" <<<"$OUT"'
check "create sends terminateAfter as the backstop" '[ "$(request 1 | jq -r .variables.input.terminateAfter)" = "2026-11-26T12:00:00Z" ]'
check "create keeps the runpodctl v2 pod shape" '[ "$(request 1 | jq -c "[.variables.input | .cloudType, .gpuCount, .gpuTypeId, .containerDiskInGb, .ports, .startSsh, .supportPublicIp, .volumeInGb, .volumeMountPath]")" = "[\"SECURE\",1,\"NVIDIA A40\",30,\"8000/http\",true,false,60,\"/root/.cache/huggingface\"]" ]'
check "a network volume replaces the per-pod volume" '[ "$(request 2 | jq -c "[.variables.input.networkVolumeId, .variables.input.volumeInGb]")" = "[\"vol-r\",null]" ]'
check "create calls podFindAndDeployOnDemand" 'request 1 | jq -e ".query | contains(\"podFindAndDeployOnDemand\")" >/dev/null'
check "the API key goes through -K, never argv" '! grep -q "$KEY" "$WORK/argv.log" && grep -q "Authorization: Bearer $KEY" "$WORK/config.log"'
check "the API key is not printed" '! grep -q "$KEY" <<<"$OUT"'

echo "setup: a capacity error moves to the next GPU"
RESPONSES=('{"errors":[{"message":"There are no longer any instances available with the requested specifications."}]}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40,NVIDIA L40S"
check "retries the default pod on the second GPU" '[ "$(request 1 | jq -r .variables.input.gpuTypeId)" = "NVIDIA A40" ] && [ "$(request 2 | jq -r .variables.input.gpuTypeId)" = "NVIDIA L40S" ]'
check "the retried pod is recorded" 'grep -qx "RUNPOD_POD_ID=pod-default" "$WORK/github_env"'

echo "setup: any other error fails on the first try"
RESPONSES=('{"errors":[{"message":"Your account balance is too low to rent a pod. Please add funds to your account."}]}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40,NVIDIA L40S"
check "exits non-zero after one request" '[ "$RC" -ne 0 ] && [ "$(wc -l < "$WORK/requests.log" | tr -d " ")" = 1 ]'
check "surfaces RunPod's message" 'grep -q "balance is too low" <<<"$OUT"'
check "records no pod id" '! grep -q RUNPOD_POD_ID "$WORK/github_env"'

echo "setup: capacity exhausted on every attempt"
RESPONSES=('{"errors":[{"message":"no instances available"}]}' '{"errors":[{"message":"no instances available"}]}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_CREATE_ATTEMPTS=2
check "gives up after CREATE_ATTEMPTS" '[ "$RC" -ne 0 ] && [ "$(wc -l < "$WORK/requests.log" | tr -d " ")" = 2 ] && grep -q "after 2 attempts" <<<"$OUT"'

# Remote code: vLLM runs the model repository's Python when --trust-remote-code is set, so
# it is off unless asked for, and asking for it needs the model pinned to one commit
# (VLLM_MODEL_REVISION / VLLM_REASONING_MODEL_REVISION, a 40-hex Hugging Face commit),
# which pins the weights and the code shipped with them.
docker_args() { request "$1" | jq -r .variables.input.dockerArgs; }
SHA40="0123456789abcdef0123456789abcdef01234567"

echo "setup: remote code is off by default on both pods"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40"
check "the default pod does not trust remote code" '! docker_args 1 | grep -q -- --trust-remote-code'
check "the reasoning pod does not trust remote code" '[ -n "$(docker_args 2)" ] && ! docker_args 2 | grep -q -- --trust-remote-code'
check "both pods are still created" '[ "$(wc -l < "$WORK/requests.log" | tr -d " ")" = 2 ]'

echo "setup: remote code without a pinned revision is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created trusting remote code" '! grep -q -- --trust-remote-code "$WORK/requests.log"'
check "names the missing revision" 'grep -q VLLM_REASONING_MODEL_REVISION <<<"$OUT"'

echo "setup: remote code with a branch name as the revision is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_TRUST_REMOTE_CODE=true VLLM_MODEL_REVISION=main
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created trusting remote code" '! grep -q -- --trust-remote-code "$WORK/requests.log"'

echo "setup: remote code with a pinned revision passes the revision to vLLM"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40"
check "the reasoning pod trusts remote code" 'docker_args 2 | grep -q -- --trust-remote-code'
check "the reasoning pod pins the model revision" 'docker_args 2 | grep -q -- "--revision $SHA40"'
check "the reasoning pod pins the code revision" 'docker_args 2 | grep -q -- "--code-revision $SHA40"'
check "the default pod is unchanged" '! docker_args 1 | grep -q -- --trust-remote-code'
check "the model config is read at the pinned revision" 'grep -q "QuantTrio/GLM-4.7-Flash-AWQ/raw/$SHA40/config.json" "$WORK/hf.log"'
check "every loader configuration is read" 'grep -q "/tokenizer_config.json$" "$WORK/hf.log" && grep -q "/preprocessor_config.json$" "$WORK/hf.log" && grep -q "/processor_config.json$" "$WORK/hf.log"'

echo "setup: remote code from another repository is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
printf '%s\n' '{"auto_map":{"AutoModelForCausalLM":"other-org/other-repo--modeling.Model"}}' > "$WORK/hf-config.json"
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40"
rm -f "$WORK/hf-config.json"
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created" '[ ! -s "$WORK/requests.log" ]'
check "names the foreign repository" 'grep -q "other-org/other-repo" <<<"$OUT"'

echo "setup: a reference qualified with the selected model's own repository is accepted"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
printf '%s\n' '{"auto_map":{"AutoConfig":"QuantTrio/GLM-4.7-Flash-AWQ--configuration.ModelConfig","AutoModelForCausalLM":["QuantTrio/GLM-4.7-Flash-AWQ--modeling.Model",null]}}' > "$WORK/hf-config.json"
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40"
rm -f "$WORK/hf-config.json"
check "both pods are created" '[ "$(wc -l < "$WORK/requests.log" | tr -d " ")" = 2 ]'
check "the reasoning pod trusts remote code" 'docker_args 2 | grep -q -- --trust-remote-code'

echo "setup: a repository whose name only starts with the selected model's is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
printf '%s\n' '{"auto_map":{"AutoModelForCausalLM":"QuantTrio/GLM-4.7-Flash-AWQ-copy--modeling.Model"}}' > "$WORK/hf-config.json"
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40"
rm -f "$WORK/hf-config.json"
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created" '[ ! -s "$WORK/requests.log" ]'
check "names the other repository" 'grep -q "QuantTrio/GLM-4.7-Flash-AWQ-copy" <<<"$OUT"'

echo "setup: a config that hands loading to a versioned configuration file is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
printf '%s\n' '{"model_type":"glm","configuration_files":["config.4.0.0.json"]}' > "$WORK/hf-config.json"
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40"
rm -f "$WORK/hf-config.json"
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created" '[ ! -s "$WORK/requests.log" ]'
check "names configuration_files" 'grep -q "configuration_files" <<<"$OUT"'

echo "setup: a tokenizer that loads code from another repository is refused"
RESPONSES=('{"data":{"podFindAndDeployOnDemand":{"id":"pod-default"}}}'
  '{"data":{"podFindAndDeployOnDemand":{"id":"pod-reasoning"}}}')
printf '%s\n' '{"auto_map":{"AutoTokenizer":["other-org/tok--tokenization.Tok",null]}}' > "$WORK/hf-tokenizer_config.json"
run setup-vllm-runpod.sh VLLM_GPU_TYPE_IDS="NVIDIA A40" VLLM_REASONING_TRUST_REMOTE_CODE=true VLLM_REASONING_MODEL_REVISION="$SHA40" VLLM_HF_ENDPOINT=http://127.0.0.1:9
rm -f "$WORK/hf-tokenizer_config.json"
check "exits non-zero" '[ "$RC" -ne 0 ]'
check "no pod is created" '[ ! -s "$WORK/requests.log" ]'
check "names the tokenizer's foreign repository" 'grep -q "other-org/tok" <<<"$OUT"'
check "reads from huggingface.co, whatever the environment says" '[ -s "$WORK/hf.log" ] && ! grep -qv "^https://huggingface.co/" "$WORK/hf.log"'

echo "teardown: both pods terminated"
RESPONSES=('{"data":{"podTerminate":null}}' '{"data":{"podTerminate":null}}')
run teardown-vllm-runpod.sh RUNPOD_POD_ID=pod-default RUNPOD_REASONING_POD_ID=pod-reasoning
check "terminates each pod by id" '[ "$(request 1 | jq -r .variables.podId)" = pod-default ] && [ "$(request 2 | jq -r .variables.podId)" = pod-reasoning ]'
check "calls podTerminate" 'request 1 | jq -e ".query | contains(\"podTerminate\")" >/dev/null'
check "reports success" '[ "$RC" -eq 0 ] && [ "$(grep -c "deleted" <<<"$OUT")" = 2 ]'

echo "teardown: a failed terminate warns and does not fail the job"
RESPONSES=('{"errors":[{"message":"pod not found"}]}')
run teardown-vllm-runpod.sh RUNPOD_POD_ID=pod-default
check "warns with RunPod's message" '[ "$RC" -eq 0 ] && grep -q "pod not found" <<<"$OUT" && grep -q "::warning::Failed to delete default pod pod-default" <<<"$OUT"'

echo "teardown: nothing to delete"
RESPONSES=()
run teardown-vllm-runpod.sh
check "makes no API call" '[ "$RC" -eq 0 ] && [ ! -s "$WORK/requests.log" ]'

if [ "$fail" -ne 0 ]; then
  echo "FAILED"
  exit 1
fi
echo "all passed"