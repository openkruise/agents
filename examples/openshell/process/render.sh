#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Only generates local manifests. Use an isolated namespace for the lab.
set -euo pipefail
if [[ $# != 2 ]]; then
  echo "Usage: bash render.sh OKA_RENDERED_DIRECTORY NEW_DIRECTORY" >&2
  exit 2
fi
base=$(cd "$1" && pwd)
mkdir "$2"
dest=$(cd "$2" && pwd)
cd "$(dirname "$0")"
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0
go build -mod=readonly -trimpath -ldflags="-s -w" -o "$dest/guard" .
gzip -9cn "$dest/guard" > "$dest/guard.gz"
sum=$(shasum -a 256 "$dest/guard" | awk '{print $1}')
kubectl create configmap weekly-process --dry-run=client -o json \
  --from-file=guard.gz="$dest/guard.gz" --from-file=report.sh |
  jq '.immutable=true' > "$dest/guard.json"
kubectl -n openshell-reports create --dry-run=client --validate=false -f "$base/sandbox.yaml" -o json |
  jq -s --arg sum "$sum" '
   if map(.kind)!=["SandboxSet","SandboxClaim"] then error("unexpected input") else . end |
   .[0].spec.template.spec |= (
     .restartPolicy="Never" |
     .volumes+=[{name:"guard",configMap:{name:"weekly-process"}},{name:"stage",emptyDir:{sizeLimit:"8Mi"}}] |
     .containers[0] |= (
       if .name!="reporter" then error("expected reporter") else . end |
       .volumeMounts=[{name:"guard",mountPath:"/fixture",readOnly:true},{name:"stage",mountPath:"/stage"}] |
       .command=["/bin/sh","-ec",
         ("umask 077; gunzip -c /fixture/guard.gz >/stage/task; echo \""+$sum+
          "  /stage/task\" | sha256sum -c -; chmod 500 /stage/task; exec /stage/task /bin/sh /fixture/report.sh")]
     )
   ) | {apiVersion:"v1",kind:"List",items:.}' > "$dest/restricted.json"
