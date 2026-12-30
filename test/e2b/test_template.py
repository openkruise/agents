"""Exercise template delivery, supersession and COPY/RUN builds through the E2B SDK."""
import json
import os
import subprocess
import time
import uuid
from functools import partial

import pytest
import requests
from e2b import BuildInfo, Template
from e2b_code_interpreter import Sandbox

from utils import SANDBOX_ID_LABEL, SDK_REQUEST_TIMEOUT_SECONDS, get_sandbox_cr

BUILD_RESOURCES = {"cpu_count": 1, "memory_mb": 768}
BUILD_RESULT_PATH = "/tmp/template-result.txt"
TEMPLATE_NAME_LABEL = "e2b.agents.kruise.io/template-name"


def _kubectl(*args, stdin=None):
    cluster = os.environ.get("KIND_CLUSTER_NAME")
    context = ["--context", f"kind-{cluster}"] if cluster and os.environ.get("GITHUB_ACTIONS") == "true" else []
    return subprocess.check_output(["kubectl", *context, *args], input=stdin, text=True, timeout=120)


@pytest.fixture
def template_image(config, request):
    # The community kind deployment embeds the runtime in the test pool, but
    # cold starts from a Build use the controller's runtime injection config.
    cluster = os.environ.get("KIND_CLUSTER_NAME")
    if not cluster or os.environ.get("GITHUB_ACTIONS") != "true":
        return os.environ.get("CODE_INTERPRETER_IMG", "registry-ap-southeast-1.ack.aliyuncs.com/acs/code-interpreter:v1.6")

    pool = _get(config.test_namespace, "sandboxset", config.templates.code_interpreter)
    spec = pool["spec"]["template"]["spec"]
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

    def send(method, path, expected=200, *, api_url=config.api_url, **kwargs):
        response = requests.request(method, api_url.rstrip("/") + path, headers=headers,
                                    timeout=SDK_REQUEST_TIMEOUT_SECONDS, **kwargs)
        allowed = expected if isinstance(expected, tuple) else (expected,)
        assert response.status_code in allowed, response.text if not response.ok else path
        return response

    return send


@pytest.fixture
def template(config, sandbox_context, request, template_image, template_api):
    name = f"e2e_template-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)
    opts = {"headers": {"x-request-id": sandbox_context.request_id}, "request_timeout": SDK_REQUEST_TIMEOUT_SECONDS}

    def check_default(build):
        assert build.template_id == name
        sandbox_context.add_log_grep(build.build_id)
        build_uuid = uuid.UUID(build.build_id)
        assert build_uuid.version == 4 and str(build_uuid) == build.build_id
        if hasattr(Template, "get_info"):
            assert Template.get_info(name, **opts).default_build.build_id == build.build_id
        else:
            assert template_api("GET", f"/v2/templates/{name}").json()["defaultBuild"]["buildID"] == build.build_id

    yield name, opts, check_default

    if config.debug and getattr(request.node, "rep_call", None) and request.node.rep_call.failed:
        return
    if hasattr(Template, "delete"):
        assert Template.delete(name, **opts)
    else:
        template_api("DELETE", f"/templates/{name}", 204)
    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        # Foreground deletion also releases the unsubmitted Draft's worker.
        _wait_template_deleted(name)


def _wait_template_deleted(name):
    _kubectl("wait", "--for=delete", "sandboxtemplates", "-A", "-l", f"{TEMPLATE_NAME_LABEL}={name}", "--timeout=60s")


def eventually(read, predicate, description, timeout=60):
    deadline = time.monotonic() + timeout
    while True:
        result = read()
        if predicate(result):
            return result
        if time.monotonic() >= deadline:
            pytest.fail(f"{description}: last observed value {result!r}")
        time.sleep(1)


def _business(containers):
    return next(c for c in containers if c["name"] == "business")


@pytest.mark.timeout(300)
def test_template_static_build_and_delivery(config, template_image, template, sandbox_context, template_api):
    """Rebuilding switches the default without invalidating the original Build ID."""
    name, opts, check_default = template
    updated_image = config.images.inplace_update
    assert updated_image != template_image
    first = Template.build(Template().from_image(template_image), name, tags=["v1", "release"], **BUILD_RESOURCES, **opts)
    check_default(first)
    submit = f"/v2/templates/{name}/builds/{first.build_id}"
    template_api("POST", submit, 202, json={"fromImage": template_image})
    template_api("POST", submit, 409, json={"fromImage": updated_image})
    time.sleep(1)  # Kubernetes reservation timestamps have second precision.
    second = Template.build(Template().from_image(updated_image), name, tags=["v2", "release"], **BUILD_RESOURCES, **opts)
    check_default(second)

    _check_build_history(template_api, name, first.build_id, second.build_id, opts)
    pin = f"{name}:{first.build_id}"
    assert Template.exists(pin, **opts)
    assert not Template.exists(first.build_id, **opts)
    template_api("POST", "/sandboxes", 400, json={"templateID": f"other:{first.build_id}", "timeout": 60})
    for ref, image in [(name, updated_image), (f"{name}:stable", template_image), (pin, template_image)]:
        sandbox = sandbox_context.add(Sandbox.create(template=ref, timeout=300, **opts))
        cr = get_sandbox_cr(sandbox)
        business = _business(cr["spec"]["template"]["spec"]["containers"])
        assert not any(owner["kind"] == "SandboxTemplate" for owner in cr["metadata"].get("ownerReferences", []))
        assert business["image"] == image
        assert business["resources"]["requests"]["memory"] == f"{BUILD_RESOURCES['memory_mb']}Mi"
        assert sandbox.commands.run("echo template-ok").stdout.strip() == "template-ok"

        if ref == pin:
            Template.remove_tags(name, ["stable"], **opts)
            eventually(lambda: template_api("GET", f"/templates/{name}/tags/exists", params={"tag": "stable"}).json(),
                       lambda value: not value["exists"], "stable tag removed")
            template_api("DELETE", f"/templates/{name}", 204)
            _wait_missing(template_api, f"/templates/aliases/{name}")
            for deleted in (name, pin):
                template_api("POST", "/sandboxes", 400, json={"templateID": deleted, "timeout": 60})
            assert sandbox.commands.run("echo still-running").stdout.strip() == "still-running"

        # SDK deletion is asynchronous. Free the kind worker's CPU before the next cold start.
        sandbox_context.cleanup()
        _kubectl("wait", "--for=delete", "pod", cr["status"]["podInfo"]["name"],
                 "-n", cr["metadata"]["namespace"], "--timeout=60s")


@pytest.mark.timeout(300)
@pytest.mark.parametrize("switch_pool", [False, True], ids=["equivalent-build", "different-template"])
def test_template_static_warm_pool(template_image, template, sandbox_context, template_api, request, switch_pool):
    """Reuse equivalent stock only while the pool serves the requested template."""
    name, opts, check_default = template
    first = Template.build(Template().from_image(template_image), name, **BUILD_RESOURCES, **opts)
    check_default(first)
    version = _only_version(name)
    target, ref = name, f"{name}:warm"
    if switch_pool:
        target, ref = f"{name}-other", f"{name}:{first.build_id}"
        request.addfinalizer(lambda: template_api("DELETE", f"/templates/{target}", 204))
    build = Template.build(Template().from_image(template_image), target, tags=["warm"], **BUILD_RESOURCES, **opts)
    assert build.build_id != first.build_id
    namespace = version["metadata"]["namespace"]
    source = version["metadata"]["name"]
    new_source = f"st-{build.build_id}"
    assert source == f"st-{first.build_id}"
    pool = f"warm-{first.build_id[:8]}"
    manifest = {
        "apiVersion": version["apiVersion"], "kind": "SandboxSet",
        "metadata": {"name": pool, "namespace": namespace},
        "spec": {"replicas": 1, "templateRef": {"name": source}, "runtimes": version["spec"]["runtimes"]},
    }
    _kubectl("create", "-f", "-", stdin=json.dumps(manifest))
    try:
        _kubectl("wait", "sandboxset", pool, "-n", namespace,
                 "--for=jsonpath={.status.availableReplicas}=1", "--timeout=90s")
        (warm,) = json.loads(_kubectl("get", "sandbox", "-n", namespace, "-o", "json",
                                      "-l", f"agents.kruise.io/sandbox-pool={pool}"))["items"]
        assert warm["metadata"]["labels"]["agents.kruise.io/sandbox-template"] == source
        assert warm["metadata"]["annotations"]["agents.kruise.io/template-name"] == name
        if switch_pool:
            # The old Pod still matches the workload hash after the pool changes templates.
            _kubectl("patch", "sandboxset", pool, "-n", namespace, "--type=merge", "-p",
                     json.dumps({"spec": {"templateRef": {"name": new_source}}}))
            switched = _kubectl("wait", "sandboxset", pool, "-n", namespace, "-o", "json",
                                f"--for=jsonpath={{.status.currentRevision}}={new_source}", "--timeout=60s")
            status = json.loads(switched)["status"]
            assert status["updateRevision"] == warm["metadata"]["labels"]["agents.kruise.io/template-hash"]
            assert status["availableReplicas"] == 1

        sandbox = sandbox_context.add(Sandbox.create(template=ref, timeout=300, **opts))
        cr = get_sandbox_cr(sandbox)
        meta = cr["metadata"]
        selected = source if switch_pool else new_source
        assert meta["annotations"]["agents.kruise.io/sandbox-template"] == selected
        assert meta["annotations"]["agents.kruise.io/template-name"] == name
        assert cr["spec"]["template"]["metadata"]["labels"]["agents.kruise.io/sandbox-template"] == source
        assert not meta.get("ownerReferences")
        if switch_pool:
            assert meta["uid"] != warm["metadata"]["uid"]
            assert meta["labels"]["agents.kruise.io/claim-method"] == "cold-start"
            assert meta["annotations"]["agents.kruise.io/sandbox-priority"] == "100"
        else:
            assert meta["uid"] == warm["metadata"]["uid"]
            assert cr["status"]["podInfo"]["podUID"] == warm["status"]["podInfo"]["podUID"]
            assert meta["labels"]["agents.kruise.io/claim-method"] == "hot-start"
    finally:
        _kubectl("delete", "sandboxset", pool, "-n", namespace, "--cascade=foreground", "--timeout=60s")

    assert sandbox.commands.run("echo delivered").stdout.strip() == "delivered"


def _check_build_history(api, name, first, second, opts):
    if hasattr(Template, "list"):
        pages = Template.list(**opts)
        while pages.has_next:
            entry = next((item for item in pages.next_items() if item.template_id == name), None)
            if entry:
                assert entry.build_id == second and entry.build_count == 2
                break
        else:
            pytest.fail(f"{name} missing from template list")

    # V1 exposes the same template summary on every page, newest Build first.
    detail = f"/templates/{name}"
    page = api("GET", detail, params={"limit": 1})
    data = page.json()
    assert data["buildID"] == second and data["buildCount"] == 2
    assert {"cpuCount", "memoryMB", "diskSizeMB", "createdBy", "envdVersion", "buildStatus"} <= data.keys()
    assert [b["buildID"] for b in data["builds"]] == [second]
    page = api("GET", detail, params={"limit": 1, "nextToken": page.headers["X-Next-Token"]})
    assert [b["buildID"] for b in page.json()["builds"]] == [first]
    assert not page.headers.get("X-Next-Token")

    if hasattr(Template, "list_builds"):
        pages = Template.list_builds(name, limit=1, **opts)
        latest, = pages.next_items()
        earlier, = pages.next_items()
        assert not pages.has_next
        assert latest.build_id == second and set(latest.tags) == {"default", "v2", "release"}
        assert earlier.build_id == first and earlier.tags == ["v1"]

    params = {"limit": 1}
    for expected in (second, first):
        page = api("GET", f"/templates/{name}/tags/release/assignments", params=params).json()
        assert [entry["buildId"] for entry in page["data"]] == [expected]
        params["cursor"] = page["nextCursor"]
    assert params["cursor"] is None

    # Reassigning a tag back to an older holder must change actual delivery.
    for target, expected in [("v1", first), ("v2", second), (first, first)]:
        assigned = Template.assign_tags(f"{name}:{target}", ["stable"], **opts)
        assert assigned.build_id == expected and assigned.tags == ["stable"]
        eventually(lambda: [tag.build_id for tag in Template.get_tags(name, **opts) if tag.tag == "stable"],
                   lambda ids: ids == [expected], f"stable assigned to {expected}")
    if hasattr(Template, "list_builds"):
        matches = Template.list_builds(name, tags=["stable"], **opts).next_items()
        assert [build.build_id for build in matches] == [first]
    assert [tag.build_id for tag in Template.get_tags(name, **opts) if tag.tag == "default"] == [second]
    assert api("GET", f"/templates/{name}/tags/exists", params={"tag": "default"}).json()["exists"]
    assert api("GET", f"/templates/{name}/tags/count").json()["total"] == 5
    groups_path = f"/templates/{name}/tags/groups"
    params = {"sort": "name_asc", "tagsLimit": 1, "assignmentLimit": 1}
    groups = api("GET", groups_path, params=params).json()
    assert [group["tag"] for group in groups["tags"]] == ["default"]
    assert groups["tags"][0]["hasMore"] is True
    assert groups["tags"][0]["assignments"][0]["buildId"] == second
    params["tagsCursor"] = groups["nextCursor"]
    page = api("GET", groups_path, params=params).json()
    assert [group["tag"] for group in page["tags"]] == ["release"]


def _wait_missing(api, path):
    eventually(lambda: api("GET", path, (200, 404)).status_code, lambda code: code == 404, f"{path} no longer visible")


def _reserve(template_api, ref, opts, expected_tags=()):
    body = {"name": ref, "cpuCount": BUILD_RESOURCES["cpu_count"], "memoryMB": BUILD_RESOURCES["memory_mb"]}
    draft = template_api("POST", "/v3/templates", 202, json=body).json()
    name = ref.partition(":")[0]
    assert draft["templateID"] == name and set(draft["tags"]) == {"default", *expected_tags}
    build = BuildInfo(template_id=name, build_id=draft["buildID"], name=name, alias=name)
    assert Template.get_build_status(build, **opts).status == "waiting"
    return build


def _wait_draft_deleted(api, draft, meta):
    for kind in ("sandboxtemplate", "sandbox"):
        _kubectl("wait", "--for=delete", kind, meta["name"], "-n", meta["namespace"], "--timeout=60s")
    _wait_missing(api, f"/templates/{draft.template_id}/builds/{draft.build_id}/status")


def test_template_draft_deletion(template, template_api):
    name, opts, _ = template
    draft = _reserve(template_api, f"{name}: DrAfT ", opts, expected_tags=["draft"])
    detail = template_api("GET", f"/v2/templates/{name}").json()
    assert detail["buildStatus"] == "waiting" and detail["buildCount"] == 1
    assert "defaultBuild" not in detail
    assert template_api("GET", f"/templates/aliases/{name}").json()["templateID"] == name
    template_api("POST", "/sandboxes", 400, json={"templateID": name, "timeout": 60})
    meta = _only_version(name)["metadata"]
    box = _kubectl("get", "sandbox", meta["name"], "-n", meta["namespace"], "--ignore-not-found", "-o", "json")
    if box:
        _check_owner(json.loads(box)["metadata"], meta)
    template_api("DELETE", f"/templates/{name}", 204)
    _wait_draft_deleted(template_api, draft, meta)
    _wait_missing(template_api, f"/templates/aliases/{name}")


def test_template_superseded_draft(template, template_api, template_image):
    name, opts, check_default = template
    older = _reserve(template_api, name, opts)
    meta = _only_version(name)["metadata"]
    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        _kubectl("wait", "--for=create", "sandbox", meta["name"], "-n", meta["namespace"], "--timeout=60s")
    time.sleep(1)  # Avoid a same-second tie between reservations.
    newer = _reserve(template_api, name, opts)
    submit = f"/v2/templates/{name}/builds"
    assert "defaultBuild" not in template_api("GET", f"/v2/templates/{name}").json()
    recipe = {"fromImage": template_image}
    # Submission sees 409 until the controller starts deletion, then 404.
    rejected = template_api("POST", f"{submit}/{older.build_id}", (409, 404), json=recipe)
    if rejected.status_code == 409:
        assert "superseded by a newer reservation" in rejected.text
    _wait_draft_deleted(template_api, older, meta)

    probe = f"/templates/{name}/files/{'a' * 64}"
    if os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"):
        upload_url = template_api("GET", probe, 201).json()["url"]
        worker_id = _only_version(name)["metadata"]["labels"][SANDBOX_ID_LABEL]
        assert worker_id and worker_id in upload_url

    template_api("POST", f"{submit}/{newer.build_id}", 202, json=recipe)
    _wait_ready(newer, opts)
    check_default(newer)
    # Once the newest Draft is submitted, uploads must not fall back to the older one.
    assert "no active upload Draft" in template_api("GET", probe, 409).text


def _wait_ready(build, opts):
    status = eventually(lambda: Template.get_build_status(build, **opts),
                        lambda value: value.status in ("ready", "error"), f"Build {build.build_id} Ready")
    assert status.status == "ready", status.reason


def _get(namespace, kind, name):
    return json.loads(_kubectl("get", kind, name, "-n", namespace, "-o", "json"))


def _check_owner(meta, version):
    assert any(ref.get("controller") and ref["uid"] == version["uid"] for ref in meta["ownerReferences"])


def _versions(name):
    selector = f"{TEMPLATE_NAME_LABEL}={name}"
    return json.loads(_kubectl("get", "sandboxtemplates", "-A", "-l", selector, "-o", "json"))["items"]


def _only_version(name):
    (version,) = _versions(name)
    return version


def _placeholder_worker(name):
    meta = _only_version(name)["metadata"]
    box = _get(meta["namespace"], "sandbox", meta["name"])
    _check_owner(box["metadata"], meta)
    pod_info = box["status"]["podInfo"]
    pod = _get(meta["namespace"], "pod", pod_info["name"])
    assert pod["metadata"]["uid"] == pod_info["podUID"]
    assert _business(pod["spec"]["containers"])["image"] == os.environ["TEMPLATE_BUILD_PLACEHOLDER_IMAGE"]
    container_id = _business(pod["status"]["containerStatuses"])["containerID"]
    assert container_id
    return meta, box["metadata"]["uid"], pod_info, container_id


def _mock_checkpoint(cp, worker, expected_content, capture_succeeds):
    version, sandbox_uid, pod_info, initial_id = worker
    namespace, build_id = version["namespace"], version["name"]
    meta, spec = cp["metadata"], cp["spec"]
    _check_owner(meta, version)
    assert (spec["sandboxName"], spec["podName"]) == (build_id, pod_info["name"])
    assert spec["containers"] == ["business"] and spec["persistentContents"] == ["filesystem"]
    assert spec["keepRunning"] is True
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
    status = {"phase": "Succeeded", "checkpointId": checkpoint_id} if capture_succeeds else {
        "phase": "Failed", "message": "simulated E2E provider failure",
    }
    _kubectl("patch", "checkpoint", meta["name"], "-n", namespace, "--subresource=status",
             "--type=merge", "-p", json.dumps({
                 "metadata": {"uid": meta["uid"], "resourceVersion": meta["resourceVersion"]},
                 "status": {"observedGeneration": meta["generation"], **status},
             }))
    return checkpoint_id


# Python SDK 2.24.0 and 2.37.1 omit the upload token. The COPY job uses 2.51.0.
@pytest.mark.skipif(not os.environ.get("TEMPLATE_BUILD_PLACEHOLDER_IMAGE"),
                    reason="requires the Build Sandbox placeholder image and standalone gateway")
@pytest.mark.parametrize("capture_succeeds", [True, False], ids=["capture-success", "capture-failure"])
def test_template_copy_run_with_mock_checkpoint(config, template, tmp_path, template_image, template_api,
                                                sandbox_context, capture_succeeds):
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
    namespace, worker_name = worker[0]["namespace"], worker[0]["name"]
    assert worker_name == f"st-{build.build_id}"
    checkpoint = f"{worker_name}-checkpoint"
    time.sleep(1)  # Keep the next reservation in a later second even on fast workers.

    def checkpoint_created():
        status = Template.get_build_status(build, **opts)
        assert status.status != "error", status.reason
        return _kubectl("get", "checkpoint", checkpoint, "-n", namespace, "--ignore-not-found", "-o", "name")

    eventually(checkpoint_created, bool, f"Checkpoint {checkpoint} created", timeout=180)
    # The pending checkpoint keeps the first build in flight until the second is Ready.
    if capture_succeeds:
        newer = Template.build(Template().from_image(template_image), name, **BUILD_RESOURCES, **opts)
        check_default(newer)
    checkpoint_id = _mock_checkpoint(_get(namespace, "checkpoint", checkpoint), worker, name, capture_succeeds)
    for kind, resource in (("sandbox", worker_name), ("pod", worker[2]["name"])):
        _kubectl("wait", "--for=delete", kind, resource, "-n", namespace, "--timeout=60s")

    version = _get(namespace, "sandboxtemplate", worker_name)
    status = version["status"]
    reason = next(c["reason"] for c in status["conditions"] if c["type"] == "BuildReady")
    if capture_succeeds:
        _wait_ready(build, opts)
        assert status["observedGeneration"] == version["metadata"]["generation"]
        assert reason == "Captured"
        assert status["artifacts"] == [{"type": "checkpoint", "name": checkpoint, "value": checkpoint_id}]
        check_default(newer)
        # Pin the older captured Build. Kind can verify the restore request, but has no snapshot data.
        sandbox = sandbox_context.add(Sandbox.create(template=f"{name}:{build.build_id}", timeout=300, **opts))
        annotations = get_sandbox_cr(sandbox)["metadata"]["annotations"]
        assert annotations["agents.kruise.io/sandbox-template"] == worker_name
        assert annotations["agents.kruise.io/restore-from"] == checkpoint_id
    else:
        result = eventually(lambda: Template.get_build_status(build, **opts),
                            lambda value: value.status == "error", "provider failure published")
        assert "simulated E2E provider failure" in result.reason.message
        assert reason == "CaptureFailed"
        assert not status.get("artifacts")
        assert "defaultBuild" not in template_api("GET", f"/v2/templates/{name}").json()
        _kubectl("wait", "--for=delete", "checkpoint", checkpoint, "-n", namespace, "--timeout=60s")


requires_custom_templates = pytest.mark.skipif(
    not os.environ.get("CUSTOM_TEMPLATE_API_URL"), reason="requires the Custom Template listener")


@pytest.fixture
def custom_template(template_api, sandbox_context):
    name = f"e2e-custom-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)
    return name, partial(template_api, api_url=os.environ["CUSTOM_TEMPLATE_API_URL"])


def _wait_custom_template(api, path, expected):
    def read():
        response = api("GET", path, (200, 404))
        if response.status_code == 404:
            return None
        detail = response.json()
        assert detail["status"] != "Failed", detail
        return detail

    return eventually(read, lambda detail: (detail["status"] if detail else "Deleted") == expected,
                      f"{path} did not reach {expected}")


@requires_custom_templates
@pytest.mark.timeout(300)
def test_custom_template_lifecycle(custom_template, template_image, sandbox_context):
    """A Sandbox delivered through E2B remains usable after its source template is deleted."""
    name, api = custom_template
    containers = [
        {"name": "business", "image": template_image},
        {"name": "sidecar", "image": template_image, "command": ["sleep", "3600"]},
    ]
    created = api("POST", "/v1/templates", 201, json={"name": name, "spec": {"containers": containers}})
    path = created.headers["Location"]
    try:
        ready = _wait_custom_template(api, path, "Ready")
        template_id = created.json()["templateId"]
        assert ready["name"] == name and ready["templateId"] == template_id
        assert ready in api("GET", "/v1/templates", 200).json()

        sandbox = sandbox_context.add(Sandbox.create(
            template=template_id, timeout=300, request_timeout=SDK_REQUEST_TIMEOUT_SECONDS,
            headers={"x-request-id": sandbox_context.request_id}))
        cr = get_sandbox_cr(sandbox)
        pod = _get(cr["metadata"]["namespace"], "pod", cr["status"]["podInfo"]["name"])
        delivered = {c["name"]: c for c in pod["spec"]["containers"]}
        assert delivered["business"]["image"] == template_image
        assert delivered["sidecar"]["command"] == containers[1]["command"]
    finally:
        api("DELETE", path, 204)

    _wait_custom_template(api, path, "Deleted")
    _wait_template_deleted(name)
    assert sandbox.commands.run("echo template-ok").stdout.strip() == "template-ok"


@requires_custom_templates
def test_custom_template_invalid_spec(custom_template, template_image):
    """Pod validation rejects an unnamed container before a SandboxTemplate is stored."""
    name, api = custom_template
    body = {"name": name, "spec": {"containers": [{"image": template_image}]}}
    rejected = api("POST", "/v1/templates", 400, json=body)
    assert "containers[0].name" in rejected.text
    assert not _versions(name)
