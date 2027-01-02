#!/usr/bin/env bash
# Installs the AWS CLI from the hash-locked requirements file, for jobs that
# sign: every package is checked against its pinned SHA-256. It must run before
# any credential reaches the job, so it refuses to run when one is set.
# configure-r2.sh then configures the profile with SKIP_AWSCLI_INSTALL=true.
set -euo pipefail

for var in R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY; do
  if [[ -n "${!var:-}" ]]; then
    echo "::error::${var} is set; install the AWS CLI in a step that has no credentials" >&2
    exit 1
  fi
done
pip install --disable-pip-version-check --no-deps --require-hashes \
  -r "$(dirname "${BASH_SOURCE[0]}")/../requirements/awscli.txt"
aws --version
