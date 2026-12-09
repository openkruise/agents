#!/usr/bin/env bash
# Copyright 2026 The Kruise Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Install csi-driver-host-path into the current kubectl context for the
# volume API E2E suite (test/e2b/test_volumes.py).
#
# The pinned driver release ships sidecars that require the snapshot CRDs;
# without them the csi-snapshotter container crashloops and the hostpath
# StatefulSet never becomes ready.
#
# Usage: bash hack/setup-volume-e2e.sh
set -euo pipefail

HOSTPATH_VERSION="${HOSTPATH_VERSION:-v1.17.1}"
SNAPSHOTTER_VERSION="${SNAPSHOTTER_VERSION:-v8.2.0}"

WORKDIR="$(mktemp -d /tmp/volume-e2e.XXXXXX)"
trap 'rm -rf "${WORKDIR}"' EXIT

echo "Installing snapshot CRDs (external-snapshotter ${SNAPSHOTTER_VERSION})"
for crd in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do
  kubectl apply -f \
    "https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/${SNAPSHOTTER_VERSION}/client/config/crd/snapshot.storage.k8s.io_${crd}.yaml"
done

echo "Downloading csi-driver-host-path ${HOSTPATH_VERSION}"
curl -fsSL \
  "https://github.com/kubernetes-csi/csi-driver-host-path/archive/refs/tags/${HOSTPATH_VERSION}.tar.gz" \
  | tar xz -C "${WORKDIR}"

# deploy/kubernetes-1.30 is the real manifest directory for this release
# (kubernetes-1.31 and kubernetes-latest are symlinks to it). The script
# applies version-matched sidecar RBAC and waits for the StatefulSet.
echo "Deploying csi-driver-host-path"
(cd "${WORKDIR}/csi-driver-host-path-${HOSTPATH_VERSION#v}/deploy/kubernetes-1.30" && bash ./deploy.sh)

kubectl get pods -n default -l app.kubernetes.io/part-of=csi-driver-host-path -o wide || true
echo "csi-driver-host-path ${HOSTPATH_VERSION} installed"
