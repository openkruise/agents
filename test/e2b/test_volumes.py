"""E2E tests for the E2B-compatible volume API (--e2b-enable-volume-api).

Run via: VOLUME_E2E=true bash hack/run-e2b-e2e-test.sh \
    --test-file test/e2b/test_volumes.py -m volume_api \
    --manifests "test/e2b/assets/volume-storageclass.yaml"

Requires a kind cluster with csi-driver-host-path installed
(hack/setup-volume-e2e.sh) and sandbox-manager deployed with
--e2b-enable-volume-api. Tests exercise the HTTP contract and the backing
PVC/PV state only; no sandbox is created and nothing is ever mounted.
"""
import json
import logging
import os
import subprocess
import time
import uuid

import pytest
import requests

logger = logging.getLogger(__name__)

pytestmark = pytest.mark.volume_api


@pytest.fixture
def wait_for_sandbox():
    """Override the shared autouse warm-pool wait (utils.wait_for_sandbox).

    Volume tests never create sandboxes and the volume workflow deploys no
    SandboxSet, so waiting for Ready pool sandboxes would always time out.
    """
    yield

# Volumes live in the manager system namespace (admin team keys resolve to it).
NAMESPACE = "sandbox-system"
STORAGE_CLASS = "e2e-hostpath"
DEFAULTS_STORAGE_CLASS = "e2e-hostpath-defaults"
OWNER_ANNOTATION = "agents.kruise.io/owner"

HEADER_SIZE = "x-e2b-kruise-volume-size"
HEADER_STORAGE_CLASS = "x-e2b-kruise-volume-storage-class"
HEADER_ACCESS_MODE = "x-e2b-kruise-volume-access-mode"
HEADER_WAIT_SECONDS = "x-e2b-kruise-volume-wait-success-seconds"

MANAGER_DEPLOYMENT = "sandbox-manager"


def _unique_name():
    return f"e2e-vol-{uuid.uuid4().hex[:8]}"


def _strict_volume_e2e():
    return os.environ.get("VOLUME_E2E", "").lower() == "true"


def _headers(config, api_key=None, size="1Gi", storage_class=STORAGE_CLASS,
             access_mode="ReadWriteOnce", wait_seconds="120"):
    headers = {
        "X-API-KEY": api_key or config.api_key,
        "Content-Type": "application/json",
    }
    if size is not None:
        headers[HEADER_SIZE] = size
    if storage_class is not None:
        headers[HEADER_STORAGE_CLASS] = storage_class
    if access_mode is not None:
        headers[HEADER_ACCESS_MODE] = access_mode
    if wait_seconds is not None:
        headers[HEADER_WAIT_SECONDS] = wait_seconds
    return headers


def _kubectl(args, timeout=60, check=True, input_text=None):
    r = subprocess.run(
        ["kubectl", *args], capture_output=True, text=True,
        timeout=timeout, input=input_text,
    )
    if check and r.returncode != 0:
        raise AssertionError(f"kubectl {' '.join(args)} failed: {r.stderr}")
    return r


def _get_json(kind, name, namespace=None):
    """Return the object as dict, or None when it does not exist."""
    args = ["get", kind, name, "-o", "json"]
    if namespace:
        args += ["-n", namespace]
    r = _kubectl(args, check=False)
    if r.returncode != 0:
        if "NotFound" in r.stderr:
            return None
        raise AssertionError(f"kubectl get {kind}/{name} failed: {r.stderr}")
    return json.loads(r.stdout)


def _get_pvc(name):
    return _get_json("pvc", name, NAMESPACE)


def _get_pv(name):
    return _get_json("pv", name)


def _wait_until(fn, timeout, interval=2, desc="condition"):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        last = fn()
        if last:
            return last
        time.sleep(interval)
    raise AssertionError(f"timed out after {timeout}s waiting for {desc}; last={last}")


def _wait_pvc_bound(name, timeout=120):
    def check():
        pvc = _get_pvc(name)
        return pvc if pvc and pvc["status"].get("phase") == "Bound" else None
    return _wait_until(check, timeout, desc=f"PVC {name} Bound")


def _wait_gone(getter, name, timeout=120):
    _wait_until(lambda: getter(name) is None, timeout, desc=f"{name} deleted")


def _create_volume(config, name, api_key=None, **header_overrides):
    return requests.post(
        f"{config.api_url}/volumes",
        headers=_headers(config, api_key=api_key, **header_overrides),
        json={"name": name},
        timeout=150,
    )


def _get_volume(config, volume_id, api_key=None):
    return requests.get(
        f"{config.api_url}/volumes/{volume_id}",
        headers={"X-API-KEY": api_key or config.api_key},
        timeout=30,
    )


def _list_volumes(config, api_key=None):
    return requests.get(
        f"{config.api_url}/volumes",
        headers={"X-API-KEY": api_key or config.api_key},
        timeout=30,
    )


def _delete_volume(config, volume_id, api_key=None):
    return requests.delete(
        f"{config.api_url}/volumes/{volume_id}",
        headers={"X-API-KEY": api_key or config.api_key},
        timeout=30,
    )


@pytest.fixture(scope="module", autouse=True)
def require_volume_api(config):
    """Skip when the flag or the hostpath driver is absent, but fail in the
    dedicated volume workflow (VOLUME_E2E=true): there a disabled API or a
    missing StorageClass means a broken setup, not an optional feature."""
    strict = _strict_volume_e2e()

    def absent(msg):
        if strict:
            pytest.fail(msg)
        pytest.skip(msg)

    resp = _list_volumes(config)
    if resp.status_code == 404:
        absent("volume API disabled: deploy sandbox-manager with --e2b-enable-volume-api")
    assert resp.status_code == 200, f"GET /volumes returned {resp.status_code}: {resp.text}"
    hostpath = _get_json("storageclass", STORAGE_CLASS)
    if hostpath is None:
        absent(f"StorageClass {STORAGE_CLASS} missing: run hack/setup-volume-e2e.sh "
               "and apply test/e2b/assets/volume-storageclass.yaml")
    defaults_sc = _get_json("storageclass", DEFAULTS_STORAGE_CLASS)
    if defaults_sc is None:
        absent(f"StorageClass {DEFAULTS_STORAGE_CLASS} missing: apply "
               "test/e2b/assets/volume-storageclass.yaml")
    if strict:
        # Pin the declared fixture values so the default-class and annotation
        # tests exercise known state instead of whatever the cluster has.
        assert hostpath["metadata"].get("annotations", {}).get(
            "e2b.agents.kruise.io/default-storage-class") == "true"
        assert hostpath.get("volumeBindingMode") == "Immediate"
        annotations = defaults_sc["metadata"].get("annotations", {})
        assert annotations.get("e2b.agents.kruise.io/default-volume-size") == "2Gi"
        assert annotations.get("e2b.agents.kruise.io/default-volume-access-mode") == "ReadOnlyMany"


@pytest.fixture
def volume_cleanup(config):
    """Best-effort PVC cleanup; Delete reclaim policy removes the PV."""
    names = []
    yield names.append
    for name in names:
        _kubectl(["delete", "pvc", name, "-n", NAMESPACE, "--ignore-not-found",
                  "--wait=false"], check=False)


def test_volume_lifecycle(config, volume_cleanup):
    """Create -> PVC/PV state -> get/list -> idempotent create -> delete."""
    name = _unique_name()
    volume_cleanup(name)

    resp = _create_volume(config, name)
    assert resp.status_code == 201, resp.text
    volume = resp.json()
    assert volume["name"] == name
    volume_id = volume["volumeID"]
    assert volume_id, "create response must carry the backing PV name"

    # PVC state: Bound, bound to the returned PV. Ownership is the team
    # namespace; no per-key owner annotation is written.
    pvc = _wait_pvc_bound(name)
    assert pvc["spec"]["volumeName"] == volume_id
    assert OWNER_ANNOTATION not in pvc["metadata"].get("annotations", {})
    assert pvc["spec"]["storageClassName"] == STORAGE_CLASS
    assert pvc["spec"]["accessModes"] == ["ReadWriteOnce"]
    assert pvc["spec"]["resources"]["requests"]["storage"] == "1Gi"

    # PV state: Bound, claimRef points back at the PVC, Delete reclaim policy.
    pv = _get_pv(volume_id)
    assert pv is not None, f"PV {volume_id} must exist after create"
    assert pv["status"]["phase"] == "Bound"
    claim_ref = pv["spec"]["claimRef"]
    assert claim_ref["namespace"] == NAMESPACE
    assert claim_ref["name"] == name
    assert claim_ref["uid"] == pvc["metadata"]["uid"]
    assert pv["spec"]["capacity"]["storage"] == "1Gi"
    assert pv["spec"]["accessModes"] == ["ReadWriteOnce"]
    assert pv["spec"]["storageClassName"] == STORAGE_CLASS
    assert pv["spec"]["persistentVolumeReclaimPolicy"] == "Delete"

    # GET returns the same volume.
    resp = _get_volume(config, volume_id)
    assert resp.status_code == 200, resp.text
    assert resp.json() == {"name": name, "volumeID": volume_id, "token": ""}

    # LIST contains it.
    resp = _list_volumes(config)
    assert resp.status_code == 200, resp.text
    assert {"name": name, "volumeID": volume_id, "token": ""} in resp.json()

    # Re-creating the same name with the same specification is idempotent.
    resp = _create_volume(config, name)
    assert resp.status_code == 201, resp.text
    assert resp.json()["volumeID"] == volume_id

    # A differing specification conflicts instead of returning the binding.
    resp = _create_volume(config, name, size="2Gi")
    assert resp.status_code == 409, resp.text
    assert "different size, storage class, or access mode" in resp.json()["message"]

    # DELETE removes the PVC, and Delete reclaim removes the PV.
    resp = _delete_volume(config, volume_id)
    assert resp.status_code == 204, resp.text
    _wait_gone(_get_pvc, name)
    _wait_gone(_get_pv, volume_id)

    # After deletion every per-volume route reports 404 and list excludes it.
    assert _get_volume(config, volume_id).status_code == 404
    assert _delete_volume(config, volume_id).status_code == 404
    resp = _list_volumes(config)
    assert resp.status_code == 200
    assert all(v["name"] != name for v in resp.json())


@pytest.mark.parametrize("case", [
    "invalid-name",
    "missing-size",
    "invalid-size",
    "zero-size",
    "missing-access-mode",
    "invalid-access-mode",
    "unknown-storage-class",
    "wait-for-first-consumer",
    "invalid-wait-seconds",
])
def test_volume_create_validation(config, case, volume_cleanup):
    """Invalid create requests fail with 400 and leave no PVC behind."""
    name = _unique_name()
    overrides = {}
    message_part = None
    if case == "invalid-name":
        name = "Invalid_Volume_Name"
        message_part = "invalid volume name"
    elif case == "missing-size":
        overrides["size"] = None
        message_part = "invalid storage size"
    elif case == "invalid-size":
        overrides["size"] = "not-a-quantity"
        message_part = "invalid storage size"
    elif case == "zero-size":
        overrides["size"] = "0"
        message_part = "positive value"
    elif case == "missing-access-mode":
        overrides["access_mode"] = None
        message_part = "access mode is required"
    elif case == "invalid-access-mode":
        overrides["access_mode"] = "ReadWriteAll"
        message_part = "unsupported access mode"
    elif case == "unknown-storage-class":
        overrides["storage_class"] = "e2e-no-such-class"
        message_part = "not found"
    elif case == "wait-for-first-consumer":
        # kind's default "standard" class uses WaitForFirstConsumer.
        sc = _get_json("storageclass", "standard")
        if sc is None or sc.get("volumeBindingMode") != "WaitForFirstConsumer":
            pytest.skip("no WaitForFirstConsumer StorageClass available")
        overrides["storage_class"] = "standard"
        message_part = "WaitForFirstConsumer"
    elif case == "invalid-wait-seconds":
        overrides["wait_seconds"] = "abc"
        message_part = "invalid waitBoundSeconds"

    resp = _create_volume(config, name, **overrides)
    assert resp.status_code == 400, resp.text
    body = resp.json()
    assert body["code"] == 400
    if message_part:
        assert message_part in body["message"], body["message"]
    assert _get_pvc(name) is None, "rejected create must not leave a PVC"


def test_volume_create_default_storage_class(config, volume_cleanup):
    """An omitted storage-class header resolves the e2b-marked default class."""
    name = _unique_name()
    volume_cleanup(name)
    r = _kubectl(["get", "storageclass", "-o", "json"])
    defaults = [
        sc for sc in json.loads(r.stdout)["items"]
        if sc["metadata"].get("annotations", {}).get(
            "e2b.agents.kruise.io/default-storage-class") == "true"
    ]

    resp = _create_volume(config, name, storage_class=None)
    if not defaults:
        if _strict_volume_e2e():
            pytest.fail("VOLUME_E2E requires the default-marked StorageClass "
                        "from test/e2b/assets/volume-storageclass.yaml")
        assert resp.status_code == 400, resp.text
        assert "no default StorageClass" in resp.json()["message"]
        assert _get_pvc(name) is None
        return
    # The most recently created marked class wins.
    newest = max(defaults, key=lambda sc: sc["metadata"]["creationTimestamp"])
    if newest.get("volumeBindingMode") == "WaitForFirstConsumer":
        if _strict_volume_e2e():
            pytest.fail("VOLUME_E2E default StorageClass must use Immediate binding")
        assert resp.status_code == 400, resp.text
        assert "WaitForFirstConsumer" in resp.json()["message"]
        assert _get_pvc(name) is None
        return
    if _strict_volume_e2e():
        assert newest["metadata"]["name"] == STORAGE_CLASS

    assert resp.status_code == 201, resp.text
    pvc = _get_pvc(name)
    assert pvc["spec"]["storageClassName"] == newest["metadata"]["name"]
    volume_id = resp.json()["volumeID"]
    assert resp.json() == {"name": name, "volumeID": volume_id, "token": ""}
    resp = _delete_volume(config, volume_id)
    assert resp.status_code == 204, resp.text


def test_volume_create_storage_class_defaults(config, volume_cleanup):
    """Omitted size/access-mode headers fall back to StorageClass annotations."""
    sc = _get_json("storageclass", DEFAULTS_STORAGE_CLASS)
    if sc is None:
        msg = (f"StorageClass {DEFAULTS_STORAGE_CLASS} missing: apply "
               "test/e2b/assets/volume-storageclass.yaml")
        if _strict_volume_e2e():
            pytest.fail(msg)
        pytest.skip(msg)
    annotations = sc["metadata"].get("annotations", {})
    want_size = annotations["e2b.agents.kruise.io/default-volume-size"]
    want_mode = annotations["e2b.agents.kruise.io/default-volume-access-mode"]

    # Both headers omitted: the PVC reflects the annotation defaults.
    name = _unique_name()
    volume_cleanup(name)
    resp = _create_volume(config, name, storage_class=DEFAULTS_STORAGE_CLASS,
                          size=None, access_mode=None)
    assert resp.status_code == 201, resp.text
    pvc = _get_pvc(name)
    assert pvc["spec"]["resources"]["requests"]["storage"] == want_size
    assert pvc["spec"]["accessModes"] == [want_mode]
    assert _delete_volume(config, resp.json()["volumeID"]).status_code == 204

    # An explicit size header wins; the omitted access mode still defaults.
    name = _unique_name()
    volume_cleanup(name)
    resp = _create_volume(config, name, storage_class=DEFAULTS_STORAGE_CLASS,
                          size="3Gi", access_mode=None)
    assert resp.status_code == 201, resp.text
    pvc = _get_pvc(name)
    assert pvc["spec"]["resources"]["requests"]["storage"] == "3Gi"
    assert pvc["spec"]["accessModes"] == [want_mode]
    assert _delete_volume(config, resp.json()["volumeID"]).status_code == 204


def test_volume_not_found_semantics(config):
    """Unknown volume IDs map to 404 on get and delete."""
    missing = f"pvc-{uuid.uuid4().hex[:12]}"
    resp = _get_volume(config, missing)
    assert resp.status_code == 404, resp.text
    assert resp.json()["code"] == 404

    resp = _delete_volume(config, missing)
    assert resp.status_code == 404, resp.text


def test_volume_preexisting_team_pvc(config, volume_cleanup):
    """A pre-existing standalone bound PVC in the team namespace is a team
    volume: readable, listed, and deletable without any owner annotation."""
    name = _unique_name()
    volume_cleanup(name)
    manifest = {
        "apiVersion": "v1",
        "kind": "PersistentVolumeClaim",
        "metadata": {"name": name, "namespace": NAMESPACE},
        "spec": {
            "accessModes": ["ReadWriteOnce"],
            "storageClassName": STORAGE_CLASS,
            "resources": {"requests": {"storage": "1Gi"}},
        },
    }
    _kubectl(["apply", "-f", "-"], input_text=json.dumps(manifest))
    pvc = _wait_pvc_bound(name)
    volume_id = pvc["spec"]["volumeName"]

    resp = _get_volume(config, volume_id)
    assert resp.status_code == 200, resp.text
    assert resp.json() == {"name": name, "volumeID": volume_id, "token": ""}

    # Team volumes are listed regardless of how the claim was created.
    resp = _list_volumes(config)
    assert resp.status_code == 200
    assert {"name": name, "volumeID": volume_id, "token": ""} in resp.json()

    # Delete reclaim policy drops the PV together with the claim.
    resp = _delete_volume(config, volume_id)
    assert resp.status_code == 204, resp.text
    _wait_gone(_get_pvc, name)
    _wait_gone(_get_pv, volume_id)


def test_volume_team_sharing_and_cross_team_isolation(config, volume_cleanup):
    """Same-team keys share volumes; a foreign-team key sees them as missing."""
    name = _unique_name()
    volume_cleanup(name)
    resp = _create_volume(config, name)
    assert resp.status_code == 201, resp.text
    volume_id = resp.json()["volumeID"]
    _wait_pvc_bound(name)

    minted_key_ids = []

    def mint_key(team_name=None):
        body = {"name": f"e2e-vol-{uuid.uuid4().hex[:8]}"}
        if team_name:
            body["teamName"] = team_name

        def create():
            resp = requests.post(
                f"{config.api_url}/api-keys",
                headers={"X-API-KEY": config.api_key, "Content-Type": "application/json"},
                json=body,
                timeout=30,
            )
            # The namespace informer can lag kubectl create; retry until visible.
            if resp.status_code == 400 and "does not exist" in resp.text:
                return None
            assert resp.status_code == 201, resp.text
            key = resp.json()
            # Register immediately so a later wait failure still cleans up.
            minted_key_ids.append(key["id"])
            return key

        key = _wait_until(create, timeout=120, desc="API key created")
        # Wait until the new key authenticates (key cache propagation).
        _wait_until(
            lambda: _list_volumes(config, api_key=key["key"]).status_code == 200,
            timeout=120, desc="new API key accepted",
        )
        return key["key"], key["id"]

    foreign_ns = f"e2e-team-{uuid.uuid4().hex[:8]}"
    try:
        # A second admin-team key shares the team's volumes.
        other_key, _ = mint_key()
        assert _get_volume(config, volume_id, api_key=other_key).status_code == 200
        resp = _list_volumes(config, api_key=other_key)
        assert resp.status_code == 200
        assert any(v["volumeID"] == volume_id for v in resp.json())

        # A foreign-team key resolves to its own namespace: the team volume
        # is indistinguishable from a missing one (404) and stays intact.
        _kubectl(["create", "namespace", foreign_ns])
        foreign_key, _ = mint_key(team_name=foreign_ns)
        assert _get_volume(config, volume_id, api_key=foreign_key).status_code == 404
        assert _delete_volume(config, volume_id, api_key=foreign_key).status_code == 404
        resp = _list_volumes(config, api_key=foreign_key)
        assert resp.status_code == 200
        assert all(v["volumeID"] != volume_id for v in resp.json())
        assert _get_pvc(name) is not None, "denied delete must leave the PVC intact"

        # Delete authorization is team-scoped: any same-team key may delete.
        assert _delete_volume(config, volume_id, api_key=other_key).status_code == 204
        _wait_gone(_get_pvc, name)
        _wait_gone(_get_pv, volume_id)
    finally:
        for key_id in minted_key_ids:
            requests.delete(
                f"{config.api_url}/api-keys/{key_id}",
                headers={"X-API-KEY": config.api_key},
                timeout=30,
            )
        _kubectl(["delete", "namespace", foreign_ns, "--ignore-not-found",
                  "--wait=false"], check=False)


def test_volume_flag_gating(config):
    """With --e2b-enable-volume-api removed every volume route returns 404.

    Runs last: toggles the live deployment argument off, asserts the routes
    disappear, then restores the flag in a finally block.
    """
    def deployment_args():
        dep = _get_json("deployment", MANAGER_DEPLOYMENT, NAMESPACE)
        assert dep is not None
        return dep["spec"]["template"]["spec"]["containers"][0]["args"]

    def flag_index():
        for i, arg in enumerate(deployment_args()):
            if arg.startswith("--e2b-enable-volume-api"):
                return i
        return None

    def patch_manager(ops):
        _kubectl(["patch", "deployment", MANAGER_DEPLOYMENT, "-n", NAMESPACE,
                  "--type=json", "-p", json.dumps(ops)])
        _kubectl(["rollout", "status", f"deployment/{MANAGER_DEPLOYMENT}",
                  "-n", NAMESPACE, "--timeout=300s"], timeout=320)

    def wait_api_state(expected_status):
        _wait_until(
            lambda: _list_volumes(config).status_code == expected_status,
            timeout=180, desc=f"GET /volumes -> {expected_status}",
        )

    idx = flag_index()
    assert idx is not None, "deployment must start with --e2b-enable-volume-api"
    wait_api_state(200)

    try:
        patch_manager([{"op": "remove",
                        "path": f"/spec/template/spec/containers/0/args/{idx}"}])
        wait_api_state(404)

        name = _unique_name()
        routes = [
            ("POST", f"{config.api_url}/volumes"),
            ("GET", f"{config.api_url}/volumes"),
            ("GET", f"{config.api_url}/volumes/some-volume-id"),
            ("DELETE", f"{config.api_url}/volumes/some-volume-id"),
        ]
        for method, url in routes:
            resp = requests.request(
                method, url,
                headers=_headers(config),
                json={"name": name},
                timeout=30,
            )
            assert resp.status_code == 404, \
                f"{method} {url} with flag disabled: {resp.status_code} {resp.text}"
    finally:
        if flag_index() is None:
            patch_manager([{"op": "add",
                            "path": "/spec/template/spec/containers/0/args/-",
                            "value": "--e2b-enable-volume-api"}])
        wait_api_state(200)
