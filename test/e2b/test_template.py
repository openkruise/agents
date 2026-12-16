"""Build a static image through the E2B API and run it with the Sandbox SDK."""
import json
import os
import subprocess
import time
import uuid

import pytest
import requests
from e2b_code_interpreter import Sandbox

from utils import SDK_REQUEST_TIMEOUT_SECONDS, get_sandbox_cr


@pytest.fixture
def template_image(config, request):
    # The community kind deployment embeds the runtime in the test pool, but
    # cold starts from a Build use the controller's runtime injection config.
    cluster = os.environ.get("KIND_CLUSTER_NAME")
    if not cluster or os.environ.get("GITHUB_ACTIONS") != "true":
        return os.environ.get("CODE_INTERPRETER_IMG", "registry-ap-southeast-1.ack.aliyuncs.com/acs/code-interpreter:v1.6")

    def kubectl(*args):
        return subprocess.check_output(["kubectl", "--context", f"kind-{cluster}", *args], text=True, timeout=30)

    pool = kubectl("get", "sandboxset", config.templates.code_interpreter, "-n", config.test_namespace, "-o", "json")
    spec = json.loads(pool)["spec"]["template"]["spec"]
    business = spec["containers"][0]
    cm = "sandbox-injection-config"
    if not kubectl("get", "configmap", cm, f"{cm}-user", "-n", "sandbox-system", "--ignore-not-found", "-o", "name"):
        injection = {
            "csiSidecar": spec["initContainers"],
            "volume": spec["volumes"],
            "mainContainer": {key: business[key] for key in ("env", "volumeMounts", "lifecycle", "startupProbe")},
        }
        kubectl("create", "configmap", cm, "-n", "sandbox-system", f"--from-literal=agent-runtime={json.dumps(injection)}")
        request.addfinalizer(lambda: kubectl("delete", "configmap", cm, "-n", "sandbox-system", "--ignore-not-found"))
    return business["image"]


@pytest.fixture
def reserved_template(config, sandbox_context, request):
    name = f"e2e-template-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)
    with requests.Session() as session:
        session.headers.update({"X-API-Key": config.api_key, "x-request-id": sandbox_context.request_id})

        def api(method, path, expected=200, **kwargs):
            response = session.request(
                method, f"{config.api_url.rstrip('/')}{path}",
                timeout=SDK_REQUEST_TIMEOUT_SECONDS, **kwargs,
            )
            allowed = (expected,) if isinstance(expected, int) else expected
            assert response.status_code in allowed, f"{method} {path}: {response.status_code} {response.text}"
            return response

        reservation = api("POST", "/v3/templates", 202, json={"name": name, "memoryMB": 768}).json()
        sandbox_context.add_log_grep(reservation["buildID"])
        yield name, reservation, api

        if config.debug and getattr(request.node, "rep_call", None) and request.node.rep_call.failed:
            return
        api("DELETE", f"/templates/{name}", 204)


def test_template_static_build_and_delivery(template_image, reserved_template, sandbox_context):
    name, reservation, api = reserved_template
    assert reservation["templateID"] == name
    build_id = reservation["buildID"]
    path = f"/templates/{name}/builds/{build_id}"

    def wait_for_status(target):
        deadline = time.monotonic() + 90
        while True:
            response = api("GET", f"{path}/status", (200, 404) if target == "waiting" else 200)
            if response.status_code == 200:
                status = response.json()
                assert status["status"] != "error", status
                if status["status"] == target:
                    return
            if time.monotonic() >= deadline:
                pytest.fail(f"Build {build_id} did not reach {target}: {response.text}")
            time.sleep(1)

    # Wait for the reservation to reach the informer before submitting it.
    wait_for_status("waiting")
    api("POST", f"/v2{path}", 202, json={"fromImage": template_image})
    wait_for_status("ready")

    detail = api("GET", f"/v2/templates/{name}").json()
    assert detail["defaultBuild"]["buildID"] == build_id
    sandbox = sandbox_context.add(Sandbox.create(
        template=name, timeout=300, request_timeout=SDK_REQUEST_TIMEOUT_SECONDS,
        headers={"x-request-id": sandbox_context.request_id},
    ))
    cr = get_sandbox_cr(sandbox)
    containers = cr["spec"]["template"]["spec"]["containers"]
    business = next(c for c in containers if c["name"] == "business")
    assert business["image"] == template_image
    assert business["resources"]["requests"]["memory"] == "768Mi"
    assert sandbox.commands.run("echo template-ok").stdout.strip() == "template-ok"
