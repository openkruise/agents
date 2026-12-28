#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# Render locally. Neither mode submits a claim to Kubernetes.
set -euo pipefail
runtime_only=0
if [[ ${1:-} == --runtime-only ]]; then
  runtime_only=1
  shift
fi
if [[ $# != 2 || $1 == -* ]]; then
  echo "Usage: bash render.sh [--runtime-only] OPENSHELL_CHECKOUT NEW_DIRECTORY" >&2
  exit 2
fi

src=$(dirname "$0")
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
cp "$src/weekly.yaml" "$stage/"
if [[ $runtime_only == 0 ]]; then
  cp "$src/reports.yaml" "$stage/"
fi
cp "$1/crates/openshell-supervisor-network/data/sandbox-policy.rego" "$stage/"
(
  cd "$stage"
  echo '5b56c2c5108e6bf7d96f9e91ef2973a17e35c440643f074946e560647d4124ef  sandbox-policy.rego' |
    shasum -a 256 -c -
  if [[ $runtime_only == 1 ]]; then
    # Only the checked-in weekly example can run without a boundary check.
    echo '490a9852acaad19facef40ac6b5a4dbdc856de328703c5caa46d6e44696c80fc  weekly.yaml' |
      shasum -a 256 -c -
  elif ! openshell-prover check weekly.yaml --boundary reports.yaml --output json > proof.json ||
    ! jq -es '
      length == 1 and (.[0] |
        .schema_version == 1 and .check == "boundary" and
        .exit_code == 0 and .result == "within_boundary" and
        (.coverage.domains | type == "array" and
          index("network_l4") != null and index("network_rest") != null))' proof.json >/dev/null
  then
    echo "OpenShell could not confirm the required network boundary" >&2
    cat proof.json >&2
    exit 1
  fi
)

# Only the task policy and Rego rules go to the proxy.
KUBECONFIG=/dev/null kubectl create configmap weekly --dry-run=client --append-hash -o json \
  --from-file=data.yaml="$stage/weekly.yaml" \
  --from-file="$stage/sandbox-policy.rego" |
  jq '.immutable = true' > "$stage/policy.json"
snapshot=$(jq -er '.metadata.name' "$stage/policy.json")
sed "s/WEEKLY_SNAPSHOT/$snapshot/g" "$src/sandbox.yaml.tmpl" > "$stage/sandbox.yaml"

mkdir -- "$2"
cp "$stage"/* "$2/"
