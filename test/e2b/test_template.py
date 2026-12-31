"""Exercise template delivery, supersession and COPY/RUN builds through the E2B SDK."""
import json
import os
import subprocess
import time
import uuid

import pytest
import requests
from e2b import BuildInfo, Template
from e2b_code_interpreter import Sandbox

from utils import SANDBOX_ID_LABEL, SDK_REQUEST_TIMEOUT_SECONDS, get_sandbox_cr

BUILD_RESOURCES = {"cpu_count": 1, "memory_mb": 768}
BUILD_RESULT_PATH = "/tmp/template-result.txt"
TEMPLATE_NAME_LABEL = "e2b.agents.kruise.io/template-name"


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
def template_api(config, sandbox_context):
    # The SDK combines reservation and submission and cannot submit an existing Draft.
    headers = {"X-API-Key": config.api_key, "x-request-id": sandbox_context.request_id}

    def send(method, path, expected, **kwargs):
        response = requests.request(method, config.api_url.rstrip("/") + path, headers=headers,
                                    timeout=SDK_REQUEST_TIMEOUT_SECONDS, **kwargs)
        assert response.status_code == expected, response.text if not response.ok else path
        return response

    return send


@pytest.fixture
def template(config, sandbox_context, request, template_image, template_api):
    name = f"e2e-template-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)
    headers = {"x-request-id": sandbox_context.request_id}
    opts = {"headers": headers, "request_timeout": SDK_REQUEST_TIMEOUT_SECONDS}

    def check_default(build):
        assert build.template_id == name
        sandbox_context.add_log_grep(build.build_id)
        # Pinned SDKs lack get_info.
        detail = template_api("GET", f"/v2/templates/{name}", 200)
        expected = uuid.uuid5(uuid.NAMESPACE_URL, f"https://github.com/openkruise/agents/e2b/template-build/{build.build_id}")
        assert detail.json()["defaultBuild"]["buildID"] == str(expected)

    yield name, opts, check_default

    if config.debug and getattr(request.node, "rep_call", None) and request.node.rep_call.failed:
        return
    if hasattr(Template, "delete"):
        assert Template.delete(name, **opts)
    else:
        template_api("DELETE", f"/templates/{name}", 204)
    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        # Foreground deletion also releases the unsubmitted Draft's worker.
        _kubectl("wait", "--for=delete", "sandboxtemplates", "-A", "-l", f"{TEMPLATE_NAME_LABEL}={name}", "--timeout=60s")


def _business(containers):
    return next(c for c in containers if c["name"] == "business")


@pytest.mark.timeout(300)
def test_template_static_build_and_delivery(config, template_image, template, sandbox_context):
    """Rebuilding switches the default without invalidating the original Build ID."""
    name, opts, check_default = template
    updated_image = config.images.inplace_update
    assert updated_image != template_image
    first = Template.build(Template().from_image(template_image), name, **BUILD_RESOURCES, **opts)
    check_default(first)
    time.sleep(1)  # Kubernetes reservation timestamps have second precision.
    second = Template.build(Template().from_image(updated_image), name, **BUILD_RESOURCES, **opts)
    check_default(second)

    for ref, image in [(name, updated_image), (first.build_id, template_image)]:
        sandbox = sandbox_context.add(Sandbox.create(template=ref, timeout=300, **opts))
        cr = get_sandbox_cr(sandbox)
        business = _business(cr["spec"]["template"]["spec"]["containers"])
        assert business["image"] == image
        assert business["resources"]["requests"]["memory"] == f"{BUILD_RESOURCES['memory_mb']}Mi"
        assert sandbox.commands.run("echo template-ok").stdout.strip() == "template-ok"

        # SDK deletion is asynchronous. Free the kind worker's CPU before the next cold start.
        sandbox_context.cleanup()
        _kubectl("wait", "--for=delete", "pod", cr["status"]["podInfo"]["name"],
                 "-n", cr["metadata"]["namespace"], "--timeout=60s")


def test_template_superseded_draft(template, template_api, template_image):
    name, opts, check_default = template

    def reserve():
        body = {"name": name, "cpuCount": BUILD_RESOURCES["cpu_count"], "memoryMB": BUILD_RESOURCES["memory_mb"]}
        draft = template_api("POST", "/v3/templates", 202, json=body).json()
        build = BuildInfo(template_id=name, build_id=draft["buildID"], name=name, alias=name)
        # Wait for the reservation to be visible before testing selection by name.
        assert Template.get_build_status(build, **opts).status == "waiting"
        return build

    older = reserve()
    time.sleep(1)  # Avoid a same-second tie between reservations.
    newer = reserve()
    submit = f"/v2/templates/{name}/builds"
    recipe = {"fromImage": template_image}
    rejected = template_api("POST", f"{submit}/{older.build_id}", 409, json=recipe)
    assert "superseded by a newer reservation" in rejected.text

    probe = f"/templates/{name}/files/{'a' * 64}"
    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        upload_url = template_api("GET", probe, 201).json()["url"]
        meta = next(v["metadata"] for v in _versions(name) if v["metadata"]["name"] == newer.build_id)
        worker_id = meta["labels"].get(SANDBOX_ID_LABEL, f"{meta['namespace']}--{newer.build_id}")
        assert worker_id in upload_url

    template_api("POST", f"{submit}/{newer.build_id}", 202, json=recipe)
    _wait_ready(newer, opts)
    check_default(newer)
    # Once the newest Draft is submitted, uploads must not fall back to the older one.
    assert "no active upload Draft" in template_api("GET", probe, 409).text


def _wait_ready(build, opts):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        status = Template.get_build_status(build, **opts)
        assert status.status != "error", status.reason
        if status.status == "ready":
            return
        time.sleep(1)
    pytest.fail(f"Build {build.build_id} timed out waiting for Ready")


def _get(namespace, kind, name):
    return json.loads(_kubectl("get", kind, name, "-n", namespace, "-o", "json"))


def _check_owner(meta, version):
    assert any(ref.get("controller") and ref["uid"] == version["uid"] for ref in meta["ownerReferences"])


def _versions(name):
    selector = f"{TEMPLATE_NAME_LABEL}={name}"
    return json.loads(_kubectl("get", "sandboxtemplates", "-A", "-l", selector, "-o", "json"))["items"]


def _placeholder_worker(name):
    (version,) = _versions(name)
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
def test_template_copy_run_with_mock_checkpoint(config, template, tmp_path, template_image):
    """A submitted build can finish after a newer build without reclaiming the default."""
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
    time.sleep(1)  # Keep the next reservation in a later second even on fast workers.
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        status = Template.get_build_status(build, **opts)
        assert status.status != "error", status.reason
        if _kubectl("get", "checkpoint", checkpoint, "-n", namespace, "--ignore-not-found", "-o", "name"):
            break
        time.sleep(1)
    else:
        pytest.fail(f"Build {build.build_id} timed out waiting for checkpoint")

    # The pending checkpoint keeps the first build in flight until the second is Ready.
    newer = Template.build(Template().from_image(template_image), name, **BUILD_RESOURCES, **opts)
    check_default(newer)
    checkpoint_id = _mock_checkpoint(_get(namespace, "checkpoint", checkpoint), worker, name)
    _wait_ready(build, opts)
    ready = _get(namespace, "sandboxtemplate", build.build_id)
    assert ready["status"]["artifacts"] == [{"type": "checkpoint", "name": checkpoint, "value": checkpoint_id}]
    check_default(newer)
