#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set -eu
awk '$1=="Seccomp_filters:" {print "task filters=" $2; ok=($2>=2)} END{exit !ok}' /proc/self/status
request() {
  response=$(curl -qsS --max-time 10 --retry 4 --retry-connrefused \
      --noproxy '' --proxy http://127.0.0.1:3128 -X "$1" \
      "http://reports.openshell-reports.svc.cluster.local:8080/reports/$2" \
      -w '|%{http_code}')
  code=${response##*|}
  printf '%s /reports/%s -> %s\n' "$1" "$2" "$code"
  [ "$code" = "$3" ]
  if [ "$3" = 200 ]; then
    [ "$(printf '%s' "${response%|*}")" = weekly ]
  else
    case "$response" in *'"policy_denied"'*) ;; *) exit 1;; esac
  fi
}
request GET weekly 200
request GET monthly 403
request POST weekly 403
request GET weekly 200
echo REPORT_COMPLETE
exec sleep 600
