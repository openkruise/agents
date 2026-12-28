"""E2E tests for the E2B-compatible secrets API (--e2b-enable-secrets-api).

Run via: SECRETS_E2E=true bash hack/run-e2b-e2e-test.sh \
    --test-file test/e2b/test_secrets.py -m secrets_api

Requires sandbox-manager deployed with --e2b-enable-secrets-api. Tests call the
HTTP API directly, without the E2B SDK, and check the backing Secret objects
in the namespace --e2b-secrets-namespace points to. The network annotation
test additionally needs --e2b-network-annotation and a Ready warm pool for the
code-interpreter template.
"""
import base64
import hashlib
import json
import logging
import os
import re
import subprocess
import time
import uuid

import pytest
import requests

from utils import resolve_sandbox_cr

logger = logging.getLogger(__name__)

pytestmark = pytest.mark.secrets_api

SYSTEM_NAMESPACE = "sandbox-system"
MANAGER_DEPLOYMENT = "sandbox-manager"
# Admin API keys belong to the "admin" team.
ADMIN_TEAM = "admin"
SECRET_ID_PATTERN = re.compile(r"^sec_[0-9a-f]{32}$")
PLACEHOLDER_PATTERN = re.compile(r"^\$\{e2b\.secrets\.[a-z0-9_-]+\}$")

TEAM_ANNOTATION = "agents.kruise.io/e2b-secret-team"
NAME_ANNOTATION = "agents.kruise.io/e2b-secret-name"
RANDOMIZED_ANNOTATION = "agents.kruise.io/e2b-secret-randomized-placeholder"
METADATA_ANNOTATION = "agents.kruise.io/e2b-secret-metadata"
VERSION_ANNOTATION = "agents.kruise.io/e2b-secret-version"
UPDATED_AT_ANNOTATION = "agents.kruise.io/e2b-secret-updated-at"
NETWORK_ANNOTATION = "agents.kruise.io/e2b-network"
SECURITY_RULES_ANNOTATION = "agents.kruise.io/security-rules"


def _strict_secrets_e2e():
    return os.environ.get("SECRETS_E2E", "").lower() == "true"


def _unique_name():
    return f"e2e-secret-{uuid.uuid4().hex[:8]}"


def _headers(config, api_key=None):
    # The default key is used only when the caller passes None: an explicit
    # empty key sends no credentials.
    headers = {"Content-Type": "application/json"}
    key = config.api_key if api_key is None else api_key
    if key:
        headers["X-API-KEY"] = key
    return headers


def _kubectl(args, timeout=60, check=True):
    r = subprocess.run(["kubectl", *args], capture_output=True, text=True, timeout=timeout)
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


def _manager_args():
    dep = _get_json("deployment", MANAGER_DEPLOYMENT, SYSTEM_NAMESPACE)
    assert dep is not None, f"deployment {MANAGER_DEPLOYMENT} not found in {SYSTEM_NAMESPACE}"
    return dep["spec"]["template"]["spec"]["containers"][0]["args"]


def _flag_value(args, flag, default=None):
    """Return the value of --flag=value or --flag value, else default."""
    for i, arg in enumerate(args):
        if arg == flag and i + 1 < len(args):
            return args[i + 1]
        if arg.startswith(flag + "="):
            return arg.split("=", 1)[1]
    return default


def _has_flag(args, flag):
    return any(arg == flag or arg == f"{flag}=true" for arg in args)


def _secrets_namespace():
    return _flag_value(_manager_args(), "--e2b-secrets-namespace", SYSTEM_NAMESPACE)


def _secret_object_name(team, name):
    digest = hashlib.sha256(f"{team}/{name}".encode()).hexdigest()
    return "e2b-secret-" + digest[:40]


def _get_secret_object(name):
    return _get_json("secret", _secret_object_name(ADMIN_TEAM, name), _secrets_namespace())


def _describe(resp):
    """Failure text for a response: status and error code only.

    Secret responses carry the placeholder, which is a credential reference,
    so the response body is never echoed into an assertion message.
    """
    try:
        body = resp.json()
    except ValueError:
        body = None
    code = body.get("code") if isinstance(body, dict) else None
    return f"status={resp.status_code} code={code}"


def _create_secret(config, body, api_key=None):
    return requests.post(f"{config.api_url}/secrets", headers=_headers(config, api_key),
                         json=body, timeout=30)


def _get_secret(config, secret_id, api_key=None, **params):
    return requests.get(f"{config.api_url}/secrets/{secret_id}",
                        headers=_headers(config, api_key), params=params, timeout=30)


def _list_secrets(config, api_key=None, **params):
    return requests.get(f"{config.api_url}/secrets", headers=_headers(config, api_key),
                        params=params, timeout=30)


def _update_secret(config, secret_id, body, api_key=None):
    return requests.post(f"{config.api_url}/secrets/{secret_id}", headers=_headers(config, api_key),
                         json=body, timeout=30)


def _delete_secret(config, secret_id, api_key=None):
    return requests.delete(f"{config.api_url}/secrets/{secret_id}",
                           headers=_headers(config, api_key), timeout=30)


@pytest.fixture(scope="module", autouse=True)
def require_secrets_api(config):
    """Skip when the flag is absent, but fail in the dedicated secrets workflow
    (SECRETS_E2E=true): there a disabled API means a broken setup."""
    resp = _list_secrets(config)
    if resp.status_code == 404:
        msg = "secrets API disabled: deploy sandbox-manager with --e2b-enable-secrets-api"
        if _strict_secrets_e2e():
            pytest.fail(msg)
        pytest.skip(msg)
    assert resp.status_code == 200, f"GET /secrets returned {_describe(resp)}"


@pytest.fixture
def secret_cleanup(config):
    """Best-effort cleanup of the secrets a test created."""
    names = []
    yield names.append
    for name in names:
        _delete_secret(config, name)
        _kubectl(["delete", "secret", _secret_object_name(ADMIN_TEAM, name),
                  "-n", _secrets_namespace(), "--ignore-not-found", "--wait=false"], check=False)


def test_secret_lifecycle(config, secret_cleanup):
    """Create -> Secret object -> get/list -> update -> delete."""
    name = _unique_name()
    secret_cleanup(name)
    value = f"v-{uuid.uuid4().hex}"

    resp = _create_secret(config, {"name": name, "value": value, "metadata": {"env": "e2e"}})
    assert resp.status_code == 201, _describe(resp)
    assert resp.headers.get("Cache-Control") == "no-store"
    secret = resp.json()
    logger.info("created secret %s as %s", name, secret.get("secretID"))

    # Response contract: metadata only, never the value.
    assert set(secret) == {"secretID", "name", "currentVersion", "metadata", "createdAt",
                           "updatedAt", "placeholder", "randomizedPlaceholder"}, sorted(secret)
    # The mode is a boolean on its own, false for a name reference, as in E2B.
    assert secret["randomizedPlaceholder"] is False
    assert PLACEHOLDER_PATTERN.match(secret["secretID"]) is None
    assert SECRET_ID_PATTERN.match(secret["secretID"]), secret["secretID"]
    assert secret["name"] == name
    assert secret["currentVersion"] == 1
    assert secret["metadata"] == {"env": "e2e"}
    expected_placeholder = f"${{e2b.secrets.{name}}}"
    # Comparisons go through a boolean: pytest prints the operands of a failed
    # assert, and the placeholder must not reach the test report.
    placeholder_matches = secret["placeholder"] == expected_placeholder
    assert placeholder_matches, secret.get("secretID")
    for field in ("createdAt", "updatedAt"):
        assert re.match(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$", secret[field]), secret[field]
    assert "value" not in resp.text and value not in resp.text

    # Names are lower-cased: an upper-case create maps to the same object name.
    upper = _unique_name().upper()
    secret_cleanup(upper.lower())
    resp = _create_secret(config, {"name": upper, "value": "v"})
    assert resp.status_code == 201, _describe(resp)
    assert resp.json()["name"] == upper.lower()
    assert _get_secret_object(upper.lower()) is not None

    # Backing Secret object: deterministic name, annotations, value under apiKey.
    obj = _get_secret_object(name)
    assert obj is not None, "the Secret must exist in the configured namespace"
    assert obj["metadata"]["namespace"] == _secrets_namespace()
    assert obj["metadata"]["name"] == _secret_object_name(ADMIN_TEAM, name)
    assert obj["type"] == "Opaque"
    assert base64.b64decode(obj["data"]["apiKey"]).decode() == value
    annotations = obj["metadata"]["annotations"]
    assert annotations[TEAM_ANNOTATION] == ADMIN_TEAM
    assert annotations[NAME_ANNOTATION] == name
    assert annotations[VERSION_ANNOTATION] == "1"
    # Compared after parsing: the stored text is Go's compact JSON encoding.
    metadata_recorded = json.loads(annotations[METADATA_ANNOTATION]) == {"env": "e2e"}
    assert metadata_recorded, name
    assert re.match(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$", annotations[UPDATED_AT_ANNOTATION])
    assert RANDOMIZED_ANNOTATION not in annotations
    assert SECRET_ID_PATTERN.match("sec_" + obj["metadata"]["uid"].replace("-", ""))
    assert secret["secretID"] == "sec_" + obj["metadata"]["uid"].replace("-", "")

    # Get by ID and by canonical name; includePlaceholder=false omits the reference.
    for secret_id in (secret["secretID"], name):
        resp = _get_secret(config, secret_id)
        assert resp.status_code == 200, _describe(resp)
        same_secret = resp.json() == secret
        assert same_secret, _describe(resp)
        assert resp.headers.get("Cache-Control") == "no-store"
    resp = _get_secret(config, secret["secretID"], includePlaceholder="false")
    assert resp.status_code == 200, _describe(resp)
    placeholder_omitted = "placeholder" not in resp.json()
    assert placeholder_omitted
    # Only the reference is withheld; the mode is still reported.
    assert resp.json()["randomizedPlaceholder"] is False

    # A name is team-scoped; an upper-case path is not a canonical name.
    assert _get_secret(config, name.upper()).status_code == 404

    # List contains it and pages by creation time.
    resp = _list_secrets(config)
    assert resp.status_code == 200, _describe(resp)
    listed = secret in resp.json()
    assert listed, secret.get("secretID")
    assert resp.headers.get("Cache-Control") == "no-store"
    resp = _list_secrets(config, limit="1")
    assert resp.status_code == 200, _describe(resp)
    assert len(resp.json()) == 1
    assert "X-Next-Token" in resp.headers
    page2 = _list_secrets(config, limit="1", nextToken=resp.headers["X-Next-Token"])
    assert page2.status_code == 200, _describe(page2)
    assert page2.json()[0]["createdAt"] >= resp.json()[0]["createdAt"]

    # Duplicate names in the team conflict.
    resp = _create_secret(config, {"name": name, "value": "again"})
    assert resp.status_code == 409, _describe(resp)

    # A value update increments the version and returns no placeholder.
    resp = _update_secret(config, secret["secretID"], {"value": "v2"})
    assert resp.status_code == 200, _describe(resp)
    updated = resp.json()
    assert updated["currentVersion"] == 2
    assert updated["metadata"] == {"env": "e2e"}
    update_has_placeholder = "placeholder" in updated
    assert not update_has_placeholder
    assert updated["randomizedPlaceholder"] is False
    obj = _get_secret_object(name)
    assert base64.b64decode(obj["data"]["apiKey"]).decode() == "v2"
    assert obj["metadata"]["annotations"][VERSION_ANNOTATION] == "2"

    # A metadata-only update keeps the version and refreshes updatedAt.
    resp = _update_secret(config, name, {"metadata": {"env": "prod"}})
    assert resp.status_code == 200, _describe(resp)
    assert resp.json()["currentVersion"] == 2
    assert resp.json()["metadata"] == {"env": "prod"}
    obj = _get_secret_object(name)
    assert base64.b64decode(obj["data"]["apiKey"]).decode() == "v2"
    metadata_updated = json.loads(obj["metadata"]["annotations"][METADATA_ANNOTATION]) == {"env": "prod"}
    assert metadata_updated, name

    # Delete removes the object; every per-secret route then reports 404.
    assert _delete_secret(config, secret["secretID"]).status_code == 204
    assert _get_secret_object(name) is None
    assert _get_secret(config, secret["secretID"]).status_code == 404
    assert _update_secret(config, name, {"value": "v3"}).status_code == 404
    assert _delete_secret(config, secret["secretID"]).status_code == 404
    resp = _list_secrets(config)
    assert all(s["name"] != name for s in resp.json())


def test_secret_randomized_placeholder(config, secret_cleanup):
    """randomizedPlaceholder=true resolves only through the generated reference."""
    name = _unique_name()
    secret_cleanup(name)

    resp = _create_secret(config, {"name": name, "value": "v", "randomizedPlaceholder": True})
    assert resp.status_code == 201, _describe(resp)
    secret = resp.json()
    randomized = re.compile(r"^\$\{e2b\.secrets\.v2\.[A-Za-z0-9_-]{43}\}$")
    # E2B reports the mode as a boolean; the reference itself is the placeholder.
    randomized_text = secret["placeholder"]
    # The randomized placeholder is the credential: only the secret ID is reported.
    randomized_well_formed = randomized.match(randomized_text) is not None
    assert randomized_well_formed, secret.get("secretID")
    assert set(secret) == {"secretID", "name", "currentVersion", "metadata", "createdAt",
                           "updatedAt", "placeholder", "randomizedPlaceholder"}, sorted(secret)
    assert secret["randomizedPlaceholder"] is True
    assert secret["metadata"] == {}

    annotations = _get_secret_object(name)["metadata"]["annotations"]
    randomized_recorded = annotations[RANDOMIZED_ANNOTATION] == randomized_text
    assert randomized_recorded, secret.get("secretID")

    # The randomized placeholder is the credential: an update never returns it.
    # The mode is not, and is reported like on any other response.
    resp = _update_secret(config, secret["secretID"], {"value": "v2"})
    assert resp.status_code == 200, _describe(resp)
    assert resp.json()["randomizedPlaceholder"] is True
    body = resp.text
    update_leaks_reference = any(part in body for part in ('"placeholder"', randomized_text))
    assert not update_leaks_reference, secret.get("secretID")


@pytest.mark.parametrize("case", [
    "invalid-name",
    "reserved-prefix",
    "missing-value",
    "upper-case-id",
    "unknown-id",
    "bad-include-placeholder",
    "zero-limit",
    "bad-next-token",
    "empty-update",
])
def test_secret_invalid_requests(config, case):
    """Invalid requests fail with the documented status and store nothing."""
    name = _unique_name()
    body = {"name": name, "value": "v"}
    if case == "invalid-name":
        body["name"] = "has spaces"
    elif case == "reserved-prefix":
        body["name"] = "sec_" + name
    elif case == "missing-value":
        del body["value"]

    if case in ("invalid-name", "reserved-prefix", "missing-value"):
        resp = _create_secret(config, body)
        assert resp.status_code == 400, _describe(resp)
        assert resp.json()["code"] == 400
        assert _get_secret_object(name) is None
        return

    if case == "upper-case-id":
        assert _get_secret(config, name.upper()).status_code == 404
    elif case == "unknown-id":
        assert _get_secret(config, "sec_" + "0" * 32).status_code == 404
    elif case == "bad-include-placeholder":
        assert _get_secret(config, "sec_" + "0" * 32, includePlaceholder="yes").status_code == 400
    elif case == "zero-limit":
        resp = _list_secrets(config, limit="0")
        assert resp.status_code == 400, _describe(resp)
        assert "limit" in resp.json()["message"]
    elif case == "bad-next-token":
        resp = _list_secrets(config, nextToken="not-a-token")
        assert resp.status_code == 400, _describe(resp)
        assert "nextToken" in resp.json()["message"]
    elif case == "empty-update":
        assert _update_secret(config, name, {}).status_code == 400


def test_secret_requires_api_key(config):
    """Without an API key every secrets route answers 401 and is never cached.
    Skipped when the deployment runs with authentication disabled, except in the
    dedicated secrets workflow, where authentication must be on."""
    if _list_secrets(config, api_key="").status_code != 401:
        msg = "authentication is disabled on this deployment"
        if _strict_secrets_e2e():
            pytest.fail(msg)
        pytest.skip(msg)
    for method, path in (("POST", "/secrets"), ("GET", "/secrets"),
                         ("GET", "/secrets/sec_" + "0" * 32), ("DELETE", "/secrets/sec_" + "0" * 32),
                         ("POST", "/secrets/sec_" + "0" * 32)):
        resp = requests.request(method, f"{config.api_url}{path}", timeout=30)
        assert resp.status_code == 401, f"{method} {path}: {resp.status_code} {resp.text}"
        assert resp.headers.get("Cache-Control") == "no-store"


def test_secret_count_limit(config, secret_cleanup):
    """The team-wide limit from --e2b-max-secrets applies in the configured namespace."""
    limit = _flag_value(_manager_args(), "--e2b-max-secrets")
    if limit is None or int(limit) > 5:
        # The dedicated workflow sets a small limit. Anything else there means
        # the deployment does not run the configuration under test, so the case
        # must not be skipped.
        msg = f"--e2b-max-secrets is {limit or 'unset'}, not a small value"
        if _strict_secrets_e2e():
            pytest.fail(msg)
        pytest.skip(msg)
    limit = int(limit)

    existing = _list_secrets(config).json()
    if len(existing) >= limit:
        # The team is already at its limit, so no create can go through and the
        # recovery after a delete cannot be observed either. Secrets that other
        # users hold are not removed to make room.
        msg = f"the admin team already holds {len(existing)} secrets, the limit is {limit}"
        if _strict_secrets_e2e():
            pytest.fail(msg)
        pytest.skip(msg)
    created = []
    for _ in range(limit - len(existing)):
        name = _unique_name()
        resp = _create_secret(config, {"name": name, "value": "v"})
        assert resp.status_code == 201, _describe(resp)
        created.append(name)
        secret_cleanup(name)
    assert len(_list_secrets(config).json()) == limit

    name = _unique_name()
    resp = _create_secret(config, {"name": name, "value": "v"})
    assert resp.status_code == 403, _describe(resp)
    assert resp.json()["code"] == 403
    assert _get_secret_object(name) is None

    # Freeing one slot lets the next create through, which also proves the
    # informer watches the configured namespace.
    assert _delete_secret(config, created[0]).status_code == 204
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        resp = _create_secret(config, {"name": name, "value": "v"})
        if resp.status_code == 201:
            secret_cleanup(name)
            break
        assert resp.status_code == 403, _describe(resp)
        time.sleep(2)
    else:
        raise AssertionError("create still rejected after a slot was freed")


def test_sandbox_records_placeholder_rules(config):
    """With --e2b-network-annotation, placeholder rules land in e2b-network with
    the owning team; security-rules carries no header rules."""
    if not _has_flag(_manager_args(), "--e2b-network-annotation"):
        msg = "network annotation backend disabled: deploy with --e2b-network-annotation"
        if _strict_secrets_e2e():
            pytest.fail(msg)
        pytest.skip(msg)

    name = _unique_name()
    resp = _create_secret(config, {"name": name, "value": "v"})
    assert resp.status_code == 201, _describe(resp)
    placeholder = resp.json()["placeholder"]
    rules = {"api.example.com": [{"transform": {"headers": {"X-Token": f"Bearer {placeholder}"}}}]}

    resp = requests.post(
        f"{config.api_url}/sandboxes",
        headers=_headers(config),
        json={"templateID": config.templates.code_interpreter, "timeout": 300, "network": {"rules": rules}},
        timeout=180,
    )
    sandbox_id = None
    try:
        assert resp.status_code in (200, 201), resp.text
        sandbox = resp.json()
        sandbox_id = sandbox["sandboxID"]
        namespace, cr_name = resolve_sandbox_cr(sandbox_id, sandbox.get("metadata"))
        assert namespace and cr_name, f"could not resolve Sandbox CR for {sandbox['sandboxID']}"
        cr = _get_json("sandbox", cr_name, namespace)
        annotations = cr["metadata"]["annotations"]

        network = json.loads(annotations[NETWORK_ANNOTATION])
        assert network["team"] == ADMIN_TEAM
        expected_rules = {"api.example.com": [{"transform": {"headers": {"x-token": f"Bearer {placeholder}"}}}]}
        rules_match = network["network"]["rules"] == expected_rules
        assert rules_match, sandbox_id
        security_rules = annotations.get(SECURITY_RULES_ANNOTATION, "")
        assert "headerManipulation" not in security_rules and placeholder not in security_rules
    finally:
        if sandbox_id:
            requests.delete(f"{config.api_url}/sandboxes/{sandbox_id}", headers=_headers(config), timeout=60)
        _delete_secret(config, name)


def test_placeholder_rules_rejected_without_annotation_backend(config):
    """With --e2b-network-annotation absent, create rejects placeholder rules.

    Skipped when the backend is enabled: that deployment is covered by
    test_sandbox_records_placeholder_rules."""
    if _has_flag(_manager_args(), "--e2b-network-annotation"):
        pytest.skip("network annotation backend enabled on this deployment")

    name = _unique_name()
    resp = _create_secret(config, {"name": name, "value": "v"})
    assert resp.status_code == 201, _describe(resp)
    placeholder = resp.json()["placeholder"]
    try:
        resp = requests.post(
            f"{config.api_url}/sandboxes",
            headers=_headers(config),
            json={"templateID": config.templates.code_interpreter, "timeout": 60,
                  "network": {"rules": {"api.example.com": [
                      {"transform": {"headers": {"X-Token": f"Bearer {placeholder}"}}}]}}},
            timeout=60,
        )
        assert resp.status_code == 400, _describe(resp)
        assert "annotation backend is disabled" in resp.json()["message"]
        placeholder_leaked = placeholder in resp.text
        assert not placeholder_leaked
    finally:
        _delete_secret(config, name)
