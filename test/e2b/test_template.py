"""Exercise static template delivery and COPY/RUN builds through the E2B SDK."""
import json
import os
import subprocess
import time
import uuid

import pytest
import requests
from e2b import Template
from e2b_code_interpreter import Sandbox

from utils import SDK_REQUEST_TIMEOUT_SECONDS, get_sandbox_cr

BUILD_RESOURCES = {"cpu_count": 1, "memory_mb": 768}
BUILD_RESULT_PATH = "/tmp/template-result.txt"


def _kubectl(*args):
    cluster = os.environ.get("KIND_CLUSTER_NAME")
    context = ["--context", f"kind-{cluster}"] if cluster and os.environ.get("GITHUB_ACTIONS") == "true" else []
    return subprocess.check_output(["kubectl", *context, *args], text=True, timeout=120)


@pytest.fixture
def template_image(config, request):
    # The community kind deployment embeds the runtime in the test pool, but
    # cold starts from a Build use the controller's runtime injection config.
    cluster = os.environ.get("KIND_CLUSTER_NAME")
    if not cluster or os.environ.get("GITHUB_ACTIONS") != "true":
        return os.environ.get("CODE_INTERPRETER_IMG", "registry-ap-southeast-1.ack.aliyuncs.com/acs/code-interpreter:v1.6")

    pool = _kubectl("get", "sandboxset", config.templates.code_interpreter, "-n", config.test_namespace, "-o", "json")
    spec = json.loads(pool)["spec"]["template"]["spec"]
    business = spec["containers"][0]
    cm = "sandbox-injection-config"
    if not _kubectl("get", "configmap", cm, f"{cm}-user", "-n", "sandbox-system", "--ignore-not-found", "-o", "name"):
        injection = {
            "csiSidecar": spec["initContainers"],
            "volume": spec["volumes"],
            "mainContainer": {key: business[key] for key in ("env", "volumeMounts", "lifecycle", "startupProbe")},
        }
        _kubectl("create", "configmap", cm, "-n", "sandbox-system", f"--from-literal=agent-runtime={json.dumps(injection)}")
        request.addfinalizer(lambda: _kubectl("delete", "configmap", cm, "-n", "sandbox-system", "--ignore-not-found"))
    return business["image"]


@pytest.fixture
def template(config, sandbox_context, request, template_image):
    name = f"e2e-template-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)
    headers = {"x-request-id": sandbox_context.request_id}
    opts = {"headers": headers, "request_timeout": SDK_REQUEST_TIMEOUT_SECONDS}
    rest = {"headers": {"X-API-Key": config.api_key, **headers}, "timeout": SDK_REQUEST_TIMEOUT_SECONDS}
    url = config.api_url.rstrip("/")

    def check_default(build):
        assert build.template_id == name
        sandbox_context.add_log_grep(build.build_id)
        # Pinned SDKs lack get_info, and newer ones parse defaultBuild.buildID as a UUID.
        detail = requests.get(f"{url}/v2/templates/{name}", **rest)
        assert detail.status_code == 200, detail.text
        assert detail.json()["defaultBuild"]["buildID"] == build.build_id

    yield name, opts, check_default

    if config.debug and getattr(request.node, "rep_call", None) and request.node.rep_call.failed:
        return
    if hasattr(Template, "delete"):
        assert Template.delete(name, **opts)
    else:
        response = requests.delete(f"{url}/templates/{name}", **rest)
        assert response.status_code == 204, response.text


def _business(containers):
    return next(c for c in containers if c["name"] == "business")


@pytest.mark.timeout(300)
def test_template_static_build_and_delivery(template_image, template, sandbox_context):
    name, opts, check_default = template
    build = Template.build(Template().from_image(template_image), name, **BUILD_RESOURCES, **opts)
    check_default(build)

    sandbox = sandbox_context.add(Sandbox.create(template=name, timeout=300, **opts))
    cr = get_sandbox_cr(sandbox)
    business = _business(cr["spec"]["template"]["spec"]["containers"])
    assert business["image"] == template_image
    assert business["resources"]["requests"]["memory"] == f"{BUILD_RESOURCES['memory_mb']}Mi"
    assert sandbox.commands.run("echo template-ok").stdout.strip() == "template-ok"

    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        # SDK deletion is asynchronous. Free the single kind worker's CPU before the next Build.
        sandbox_context.cleanup()
        _kubectl("wait", "--for=delete", "pod", cr["status"]["podInfo"]["name"],
                 "-n", cr["metadata"]["namespace"], "--timeout=60s")


def _get(namespace, kind, name):
    return json.loads(_kubectl("get", kind, name, "-n", namespace, "-o", "json"))


def _check_owner(meta, version):
    assert any(ref.get("controller") and ref["uid"] == version["uid"] for ref in meta["ownerReferences"])


def _placeholder_worker(name):
    selector = f"e2b.agents.kruise.io/template-name={name}"
    (version,) = json.loads(_kubectl("get", "sandboxtemplates", "-A", "-l", selector, "-o", "json"))["items"]
    meta = version["metadata"]
    box = _get(meta["namespace"], "sandbox", meta["name"])
    _check_owner(box["metadata"], meta)
    pod_info = box["status"]["podInfo"]
    pod = _get(meta["namespace"], "pod", pod_info["name"])
    assert pod["metadata"]["uid"] == pod_info["podUID"]
    assert _business(pod["spec"]["containers"])["image"] == os.environ["TEMPLATE_BUILD_PLACEHOLDER_IMAGE"]
    container_id = _business(pod["status"]["containerStatuses"])["containerID"]
    assert container_id
    return meta, box["metadata"]["uid"], pod_info, container_id


def _mock_checkpoint(cp, worker, expected_content):
    version, sandbox_uid, pod_info, initial_id = worker
    namespace, build_id = version["namespace"], version["name"]
    meta, spec = cp["metadata"], cp["spec"]
    _check_owner(meta, version)
    assert (spec["sandboxName"], spec["podName"]) == (build_id, pod_info["name"])
    assert cp.get("status", {}).get("phase") not in ("Failed", "Succeeded")

    built = _get(namespace, "sandboxtemplate", build_id)
    condition = next(c for c in built["status"]["conditions"] if c["type"] == "BuildReady")
    assert condition["reason"] == "Provisioned", condition
    identity = json.loads(built["metadata"]["annotations"]["e2b.agents.kruise.io/template-execution-identity"])
    assert identity["sandboxUID"] == sandbox_uid
    assert identity["podUID"] == pod_info["podUID"]
    assert identity["containerID"] and identity["containerID"] != initial_id

    result = _kubectl("exec", "-n", namespace, pod_info["name"], "-c", "business", "--", "cat", BUILD_RESULT_PATH)
    assert result == expected_content

    # Only the snapshot provider is mocked. The controller must publish the artifact.
    checkpoint_id = f"mock-{build_id}"
    _kubectl("patch", "checkpoint", meta["name"], "-n", namespace, "--subresource=status",
             "--type=merge", "-p", json.dumps({
                 "metadata": {"resourceVersion": meta["resourceVersion"]},
                 "status": {"phase": "Succeeded", "observedGeneration": meta["generation"],
                            "checkpointId": checkpoint_id},
             }))
    return checkpoint_id


@pytest.mark.skipif(not os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"),
                    reason="requires the Build Sandbox placeholder image and standalone gateway")
def test_template_copy_run_with_mock_checkpoint(config, template, tmp_path):
    name, opts, check_default = template
    assert config.images.inplace_update != os.environ["TEMPLATE_BUILD_PLACEHOLDER_IMAGE"]
    (tmp_path / "input.txt").write_text(name)
    # /root/test-file is baked into the target image by the E2E Dockerfile.
    recipe = (
        Template(file_context_path=tmp_path)
        .from_image(config.images.inplace_update)
        .copy("input.txt", "/tmp/template-input.txt")
        .run_cmd(f"grep -Fxq xxxx /root/test-file && cp /tmp/template-input.txt {BUILD_RESULT_PATH}")
    )

    worker = None

    def on_build_logs(entry):
        nonlocal worker
        # SDK 2.51.0 invokes this synchronously after PUT and before submitting the new image.
        if entry.message == "All file uploads completed":
            worker = _placeholder_worker(name)

    build = Template.build_in_background(recipe, name, on_build_logs=on_build_logs, **BUILD_RESOURCES, **opts)
    assert worker is not None, "SDK did not report upload completion"
    version = worker[0]
    assert version["name"] == build.build_id
    namespace = version["namespace"]
    checkpoint = f"{build.build_id}-checkpoint"
    checkpoint_id = None
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        status = Template.get_build_status(build, **opts)
        assert status.status != "error", status.reason
        if status.status == "ready":
            break
        if not checkpoint_id:
            raw = _kubectl("get", "checkpoint", checkpoint, "-n", namespace, "--ignore-not-found", "-o", "json")
            if raw.strip():
                checkpoint_id = _mock_checkpoint(json.loads(raw), worker, name)
        time.sleep(1)
    else:
        pytest.fail(f"Build {build.build_id} timed out waiting for {'Ready' if checkpoint_id else checkpoint}")

    assert checkpoint_id
    ready = _get(namespace, "sandboxtemplate", build.build_id)
    assert ready["status"]["artifacts"] == [{"type": "checkpoint", "name": checkpoint, "value": checkpoint_id}]
    check_default(build)
