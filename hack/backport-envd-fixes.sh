#!/usr/bin/env bash
# Backports upstream envd process-stream fixes onto the 2025.33 checkout (#1174).
# Run from the root of the e2b-dev/infra checkout.
# Remove this script once the envd pin is 2026.29 or later.
set -euo pipefail

process=packages/envd/internal/services/process

# pick COMMIT FILE...: apply the changes one upstream commit made to FILE...
pick() {
  local commit=$1
  shift
  git fetch --quiet --depth=2 origin "$commit"
  git diff "$commit^" "$commit" -- "$@" | git apply
}

# e2b-dev/runtime#2579: fan-out deadlock when a subscriber stops reading
pick a67f9830cda7abf0dc6830263aa61049c6303547 "$process/handler/multiplex.go"

# e2b-dev/runtime#2643: data race when a subscriber is removed mid-fan-out
pick a2bb1cbd41571ed7ffc24bf69efbaac01ed1b0f3 "$process/handler/multiplex.go"

# e2b-dev/runtime#2596: wait for the stream sender before the handler returns
pick a9050678ab619cc958b5050a6dfddaa5e3dd0ea2 "$process/connect.go" "$process/start.go"

# e2b-dev/runtime#3256: Start no longer blocks after request cancellation
pick 04317f8a2270ba7c5d4991937c34c5b388a4bd07 "$process/start.go"
