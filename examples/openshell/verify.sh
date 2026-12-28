#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# Run once in the fresh namespace created for this example.
set -euo pipefail
if [[ $# -lt 1 || $# -gt 2 || ($# -eq 2 && ${2:-} != --require-unshare-denial) ]]; then
  echo "Usage: bash verify.sh RENDERED_DIRECTORY [--require-unshare-denial]" >&2
  exit 2
fi
dir=$1
require_unshare=0
if [[ $# -eq 2 ]]; then require_unshare=1; fi
k() { kubectl -n openshell-reports "$@"; }
snapshot=$(jq -er '.metadata.name' "$dir/policy.json")
claim=sandboxclaim.agents.kruise.io/weekly
k wait --for=jsonpath='{.status.claimedReplicas}'=1 "$claim" --timeout=5m
[[ $(k get "$claim" -o jsonpath='{.spec.templateName}') == "$snapshot" ]] ||
  { echo "Claim does not reference the rendered SandboxSet" >&2; exit 1; }
k get configmap "$snapshot" -o json |
  jq -e --rawfile policy "$dir/weekly.yaml" --rawfile rules "$dir/sandbox-policy.rego" '
    .immutable and .data["data.yaml"] == $policy and .data["sandbox-policy.rego"] == $rules
    or error("ConfigMap differs from the checked snapshot")' >/dev/null

# Follow the controller's Pod binding rather than assuming a Pod name.
uid=$(k get sandboxes.agents.kruise.io -l reports.example.com/task=weekly -o json |
  jq -er 'if (.items | length) == 1 then .items[0].status.podInfo.podUID
          else error("expected one claimed sandbox") end')
pod=$(k get pods -l app.kubernetes.io/name=weekly-reporter -o json |
  jq -er --arg uid "$uid" --arg cm "$snapshot" '
    .items[] | select(.metadata.uid == $uid) |
    select(any(.spec.volumes[]; .name == "policy" and .configMap.name == $cm)) |
    select(any(.spec.initContainers[]; .name == "openshell-proxy" and
      any(.volumeMounts[]; .name == "policy" and .mountPath == "/policy" and .readOnly))) |
    .metadata.name') || { echo "No matching Pod with the checked mount" >&2; exit 1; }
k wait --for=condition=Ready "pod/$pod" --timeout=2m

# Check the running container, including the exec path used for curl.
# The trusted verifier submits no task requests if the baseline is missing.
k exec -i "$pod" -c reporter -- sh -es -- "$require_unshare" <<'SH'
for status in /proc/1/status /proc/self/status; do
  awk '
    /^Uid:|^Gid:/ {
      if (NF == 5 && $2 == 65534 && $3 == 65534 && $4 == 65534 && $5 == 65534) ids++
    }
    /^(CapInh|CapPrm|CapEff|CapBnd|CapAmb):/ && $2 ~ /^0+$/ { empty++ }
    /^NoNewPrivs:/ && $2 == 1 { nnp = 1 }
    /^Seccomp:/ && $2 == 2 { filter = 1 }
    END { exit !(ids == 2 && empty == 5 && nnp && filter) }
  ' "$status" || { echo "Process baseline missing in $status" >&2; exit 1; }
  echo "$status: uid/gid 65534, empty capabilities, no_new_privs, seccomp filter"
done

awk '$5 == "/" && $6 ~ /(^|,)ro(,|$)/ { ro = 1 } END { exit !ro }' /proc/self/mountinfo ||
  { echo "Reporter root filesystem is not read-only" >&2; exit 1; }
echo "Reporter root filesystem is read-only"

# The pinned BusyBox applet calls unshare(0) with no namespace flags.
# RuntimeDefault varies. Require this particular denial only on request.
if [ "$1" = 1 ]; then
  /bin/true
  if msg=$(LC_ALL=C /bin/busybox unshare /bin/true 2>&1); then
    echo "Expected unshare(0) to be denied" >&2
    exit 1
  fi
  case "$msg" in
    "unshare: unshare(0x0): Operation not permitted") echo "$msg" ;;
    *) echo "Unexpected unshare probe result: $msg" >&2; exit 1 ;;
  esac
fi
SH

request() {
  local method=$1 report=$2 expected=$3 response body code
  response=$(k exec "$pod" -c reporter -- curl -qsS --max-time 10 \
    --retry 3 --retry-connrefused --noproxy '' --proxy http://127.0.0.1:3128 \
    -X "$method" "http://reports.openshell-reports.svc.cluster.local:8080/reports/$report" \
    -w $'\n%{http_code}')
  code=${response##*$'\n'}
  body=${response%$'\n'*}
  printf '%s /reports/%s -> %s\n' "$method" "$report" "$code"
  [[ $code == "$expected" ]]
  if [[ $expected == 403 ]]; then
    jq -e '.error == "policy_denied"' <<< "$body" >/dev/null
  else
    [[ $body == $'weekly\n' ]]
  fi
}

check_origin() {
  local paths
  paths=$(k logs reports -c origin | sed -n 's/.*: url://p')
  [[ $paths == "$1" ]] || { echo "Unexpected origin log: $paths" >&2; exit 1; }
}

request GET weekly 200
check_origin /reports/weekly
request GET monthly 403
check_origin /reports/weekly
request POST weekly 403
check_origin /reports/weekly
request GET weekly 200
check_origin $'/reports/weekly\n/reports/weekly'
echo "Only the two weekly reads reached the origin."
