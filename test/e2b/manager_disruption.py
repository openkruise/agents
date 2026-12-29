# Copyright 2026 The OpenKruise Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Exercise sandbox-manager disruption through its Service in a disposable Kind cluster."""

import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import http.client
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import threading
import time
from uuid import uuid4


SYSTEM = "sandbox-system"
PROBE_NAMESPACE = "manager-disruption-probe"
LIST_TEAM = "manager-disruption-list"
CREATE_TEAM = "manager-disruption-create"
SERVICE = "sandbox-manager.sandbox-system.svc.cluster.local"
MANAGER_SELECTOR = "component=sandbox-manager,app.kubernetes.io/name=sandbox-manager"
SANDBOXES = "/v2/sandboxes"
MARKER = "manager-disruption"
FIXTURE = SANDBOXES + "?limit=100&disruption-fixture=" + MARKER
TEMPLATE = "disruption-cold"
KEYS = Path("/tmp/manager-disruption-keys.json")
LIST_QPS = 10
LIST_WORKERS = 4
LIST_TIMEOUT = 4
CREATE_TIMEOUT = 35
STEADY = 6
CREATE_LOCK = "sandbox locked"
CREATE_WAIT = "should wait for sandbox ready"
DRAIN_START = "Waiting for E2B business traffic to become idle"
DRAIN_END = "E2B business traffic idle; admission sealed"
SUCCESS = "API Success"
HTTP_OK = {"list": 200, "create": 201}


def request(connection, key, method, route, payload=None, request_id=None):
    headers = {"X-API-Key": key, "Host": "api.localhost", "X-Request-ID": request_id or uuid4().hex}
    if payload is not None:
        headers["Content-Type"] = "application/json"
        payload = json.dumps(payload)
    connection.request(method, route, payload, headers)
    with connection.getresponse() as response:
        body = response.read()
        return response.status, response.getheaders(), body


def create_body(metadata):
    return {"templateID": TEMPLATE, "secure": False, "timeout": 1800,
            "metadata": {"e2b.agents.kruise.io/skip-init-runtime": "true",
                         "e2b.agents.kruise.io/claim-timeout-seconds": str(CREATE_TIMEOUT - 5), **metadata}}


def seed_probe(manager_ips):
    def call(method, route, key, body=None, endpoint=SERVICE):
        connection = http.client.HTTPConnection(endpoint, 8080, timeout=CREATE_TIMEOUT)
        try:
            status, _, data = request(connection, key, method, route, body)
        finally:
            connection.close()
        if route == "/teams" and status == 401:
            return None
        if status not in (200, 201):
            raise RuntimeError(f"Fixture request {method} {route}: HTTP {status}")
        return json.loads(data)

    keys = {}
    # The community Kind deployment deliberately ships a synthetic bootstrap key.
    for team in (LIST_TEAM, CREATE_TEAM):
        key = call("POST", "/api-keys", "some-api-key", {"name": MARKER, "teamName": team})["key"]
        # Secret-backed keys converge through informers. Verify every replica before seeding via the Service.
        for endpoint in manager_ips:
            for _ in range(15):
                teams = call("GET", "/teams", key, endpoint=endpoint)
                if teams is not None:
                    if [item["name"] for item in teams if item["isDefault"]] != [team]:
                        raise RuntimeError(f"Unexpected fixture key scope for {team}")
                    break
                time.sleep(1)
            else:
                raise RuntimeError(f"Fixture key did not propagate to all Manager Pods for {team}")
        keys[team] = key
    os.umask(0o077)
    KEYS.write_text(json.dumps(keys))
    with ThreadPoolExecutor(max_workers=2) as executor:
        ids = list(executor.map(lambda _: call("POST", SANDBOXES, keys[LIST_TEAM],
                                               create_body({"disruption-fixture": MARKER}))["sandboxID"], range(2)))
    if len(set(ids)) != 2:
        raise RuntimeError("Expected two distinct fixture IDs")
    # Wait for both fixtures to become visible before starting the measured baseline.
    for _ in range(30):
        body = call("GET", FIXTURE, keys[LIST_TEAM])
        if sorted(item["sandboxID"] for item in body) == sorted(ids):
            print(json.dumps(sorted(ids)))
            return
        time.sleep(1)
    raise RuntimeError("List fixtures did not become visible")


def observe(connection, key, kind, request_id, expected):
    sample = {"kind": kind, "id": request_id, "sent": time.time()}
    started = time.monotonic()
    try:
        if kind == "list":
            status, pairs, raw = request(connection, key, "GET", FIXTURE, request_id=request_id)
        else:
            status, pairs, raw = request(connection, key, "POST", SANDBOXES,
                                         create_body({"disruption-request": request_id}), request_id)
        headers = {name.lower(): value for name, value in pairs}
        sample.update(status=status, connection_close=any(
            option.strip().lower() == "close" for option in headers.get("connection", "").split(",")))
        if status != HTTP_OK[kind]:
            sample["error"] = f"HTTP {status}"
        elif headers.get("x-request-id") != request_id:
            sample["error"] = "request ID mismatch"
        elif kind == "list":
            body = json.loads(raw)
            ids = sorted(row["sandboxID"] for row in body)
            if ids != expected or headers.get("x-next-token"):
                sample.update(error="List fixture mismatch", sandbox_ids=ids,
                              has_next_page=bool(headers.get("x-next-token")))
        else:
            body = json.loads(raw)
            sandbox_id = body["sandboxID"]
            reference = body["metadata"]["e2b.agents.kruise.io/sandbox-resource"]
            if not sandbox_id or not reference.startswith(CREATE_TEAM + "/"):
                raise ValueError("Invalid Create Sandbox identity")
            sample.update(sandbox_id=sandbox_id, resource=reference)
    except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError) as error:
        connection.close()
        sample["error"] = type(error).__name__
    if time.monotonic() - started > (LIST_TIMEOUT if kind == "list" else CREATE_TIMEOUT):
        sample.setdefault("error", "request deadline exceeded")
    sample["finished"] = time.time()
    return sample


def run_probe(stem, expected, eviction_id):
    keys = json.loads(KEYS.read_text())
    stop_file, create_file = Path(stem + ".stop"), Path(stem + ".create")
    emit_lock = threading.Lock()
    origin, wall_origin = time.monotonic(), time.time()
    period = LIST_WORKERS / LIST_QPS

    def emit(row):
        with emit_lock:
            print(json.dumps(row), flush=True)

    def list_worker(index):
        connection = http.client.HTTPConnection(SERVICE, 8080, timeout=LIST_TIMEOUT)
        due = origin + index / LIST_QPS
        sequence = 0
        try:
            while not stop_file.exists():
                time.sleep(max(due - time.monotonic(), 0))
                if stop_file.exists():
                    break
                missed = max(0, int((time.monotonic() - due) / period))
                # Keep one persistent lane; periodically reconnect the others to sample new Service backends.
                if index and sequence % 4 == 0:
                    connection.close()
                row = observe(connection, keys[LIST_TEAM], "list", uuid4().hex, expected)
                emit({**row, "worker": index, "missed": missed})
                due += (1 + missed) * period
                sequence += 1
        finally:
            connection.close()
        stop_time = origin + (stop_file.stat().st_mtime - wall_origin)
        emit({"kind": "schedule", "worker": index, "missed": max(0, math.ceil((stop_time - due) / period))})

    def create_worker():
        while not stop_file.exists() and not create_file.exists():
            time.sleep(0.1)
        while not stop_file.exists():
            connection = http.client.HTTPConnection(SERVICE, 8080, timeout=CREATE_TIMEOUT)
            try:
                emit(observe(connection, keys[CREATE_TEAM], "create", eviction_id or uuid4().hex, expected))
            finally:
                connection.close()
            if eviction_id:
                return
            for _ in range(80):
                if stop_file.exists():
                    return
                time.sleep(0.1)

    with ThreadPoolExecutor(max_workers=LIST_WORKERS + 1) as executor:
        tasks = [executor.submit(list_worker, index) for index in range(LIST_WORKERS)]
        tasks.append(executor.submit(create_worker))
        for task in tasks:
            task.result()


def evidence_line(line):
    try:
        row = json.loads(line)
    except ValueError:
        return None
    if not isinstance(row, dict):
        return None
    event = row.get("msg")
    if event in (DRAIN_START, DRAIN_END):
        return {"event": event}
    rid, api = row.get("requestID"), row.get("api")
    if not isinstance(rid, str) or not re.fullmatch(r"[0-9a-f]{32}", rid):
        return None
    if api == "GET " + SANDBOXES and event == SUCCESS:
        return {"event": event, "kind": "list", "id": rid}
    if api != "POST " + SANDBOXES or event not in (SUCCESS, CREATE_WAIT, CREATE_LOCK):
        return None
    result = {"event": event, "kind": "create", "id": rid}
    if event == CREATE_LOCK:
        if row.get("type") != "create":
            return None
        name = row.get("sandbox")
        if isinstance(name, dict):
            name = f"{name.get('namespace')}/{name.get('name')}"
        if not isinstance(name, str) or not re.fullmatch(CREATE_TEAM + r"/[a-z0-9.-]+", name):
            return None
        result["resource"] = name
    return result


class PodLogs:
    def __init__(self, kubectl):
        self.kubectl = kubectl
        self.since = datetime.now(timezone.utc).isoformat(timespec="seconds")
        self.streams = {}
        self.rows = {}

    def follow(self, pods):
        def collect(target, stream):
            for line in stream:
                event = evidence_line(line)
                if event:
                    target.append(event)

        for pod in pods:
            if pod["uid"] in self.streams or not pod["ready"]:
                continue
            process = subprocess.Popen([*self.kubectl, "-n", SYSTEM, "logs", pod["name"], "-c", "controller",
                                        "--since-time", self.since, "--follow"],
                                       stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
            target = self.rows[pod["uid"]] = []
            thread = threading.Thread(target=collect, args=(target, process.stdout))
            self.streams[pod["uid"]] = process, thread
            thread.start()

    def snapshot(self):
        return {uid: list(rows) for uid, rows in self.rows.items()}

    def stop(self):
        for process, _ in self.streams.values():
            if process.poll() is None:
                process.terminate()
        for process, thread in self.streams.values():
            try:
                process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
            thread.join()
            process.stdout.close()


def analyze_logs(logs):
    successes, resources = Counter(), defaultdict(set)
    waiting_by_pod, cold_waits, drain = {}, set(), defaultdict(set)
    for uid, rows in logs.items():
        locked, waiting, in_drain, ready_to_close = set(), set(), set(), set()
        for row in rows:
            event = row["event"]
            rid = row.get("id")
            if event == CREATE_LOCK:
                locked.add(rid)
                resources[rid].add(row["resource"])
            elif event == CREATE_WAIT and rid in locked:
                waiting.add(rid)
                cold_waits.add(rid)
            elif event == DRAIN_START:
                in_drain = set(waiting)
            elif event == SUCCESS:
                successes[rid] += 1
                waiting.discard(rid)
                if rid in in_drain:
                    ready_to_close.add(rid)
            elif event == DRAIN_END:
                for request_id in ready_to_close:
                    drain[request_id].add(uid)
                in_drain.clear()
                ready_to_close.clear()
        waiting_by_pod[uid] = waiting
    return successes, resources, waiting_by_pod, cold_waits, drain


def list_coverage(rows, logs, new_uids):
    sent = {row["id"]: row for row in rows if row["kind"] == "list" and "error" not in row}
    successes, _, _, _, _ = analyze_logs(logs)
    covered = {}
    for uid in sorted(new_uids):
        for record in logs.get(uid, ()):
            rid = record.get("id")
            if record["event"] == SUCCESS and rid in sent and successes[rid] == 1:
                covered[uid] = rid
                break
    return covered


def read_rows(path):
    return [json.loads(line) for line in path.read_text().splitlines(keepends=True) if line.endswith("\n")]


class Drill:
    def __init__(self, context, directory, image, source):
        if context != "kind-manager-disruption":
            raise ValueError("Use the disposable kind-manager-disruption context")
        self.kubectl = ["kubectl", "--context", context]
        self.directory = directory
        self.image = image
        self.report = {"source": source, "probe_image": image, "context": context, "list_qps": LIST_QPS, "scenarios": {}}

    def k(self, *args, data=None, timeout=20):
        res = subprocess.run([*self.kubectl, f"--request-timeout={timeout}s", *args], input=data,
                             text=True, capture_output=True, timeout=timeout + 2)
        if res.returncode:
            raise RuntimeError("kubectl failed: " + " ".join(args[:5]))
        return res.stdout

    def get(self, resource, namespace, *args):
        return json.loads(self.k("-n", namespace, "get", resource, *args, "-o", "json"))

    def create(self, resources):
        self.k("create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": "List", "items": resources}))

    def setup(self):
        deployment = self.get("deployment", SYSTEM, "sandbox-manager")
        selector = deployment["spec"]["selector"]["matchLabels"]
        service = self.get("service", SYSTEM, "sandbox-manager")
        if service["spec"]["selector"] != selector or deployment["spec"]["replicas"] < 2:
            raise RuntimeError("The probe must target a multi-replica Manager Service")
        self.create([{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": name}}
                     for name in (PROBE_NAMESPACE, LIST_TEAM, CREATE_TEAM)])
        template = {"spec": {"nodeSelector": {"type": "kwok"},
                             "tolerations": [{"key": "kwok.x-k8s.io/node", "operator": "Equal", "value": "fake",
                                              "effect": "NoSchedule"}],
                             "terminationGracePeriodSeconds": 1, "automountServiceAccountToken": False,
                             "containers": [{"name": "sandbox", "image": "example.invalid/kwok-sandbox:fixture"}]}}
        self.create([{"apiVersion": "agents.kruise.io/v1alpha1", "kind": "SandboxSet",
                      "metadata": {"name": TEMPLATE, "namespace": name},
                      "spec": {"replicas": 0, "pauseStrategy": {"type": "Stop"}, "template": template}}
                     for name in (LIST_TEAM, CREATE_TEAM)] + [
            {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "probe", "namespace": PROBE_NAMESPACE},
             "spec": {"restartPolicy": "Never", "automountServiceAccountToken": False,
                      "containers": [{"name": "probe", "image": self.image, "command": ["sleep", "1800"]}]}}])
        self.k("-n", PROBE_NAMESPACE, "wait", "pod/probe", "--for=condition=Ready", "--timeout=60s", timeout=65)
        for name in (LIST_TEAM, CREATE_TEAM):
            self.k("-n", name, "wait", "sandboxset/" + TEMPLATE, "--for=jsonpath={.status.observedGeneration}=1",
                   "--timeout=30s", timeout=35)
        manager_ips = [pod["ip"] for pod in self.wait_ready(None, None, set())]
        # Allow for key propagation (up to 60 s of sleeps), parallel Creates and List visibility.
        output = subprocess.run(self.probe_command("seed", json.dumps(manager_ips)), input=Path(__file__).read_text(),
                                text=True, capture_output=True, timeout=150)
        if output.returncode:
            raise RuntimeError("Fixture creation failed: " + output.stderr[-500:])
        self.expected = json.loads(output.stdout)
        self.report["list_fixture"] = self.expected
        self.verify_fake_pods(LIST_TEAM, len(self.expected))

    def verify_fake_pods(self, namespace, count):
        pods = self.get("pods", namespace)["items"]
        if len(pods) != count or any(pod["spec"].get("nodeName") != "kwok-node-0" for pod in pods):
            raise RuntimeError(f"Expected {count} Sandbox Pods on the KWOK node in {namespace}")

    def probe_command(self, *args):
        return [*self.kubectl, "-n", PROBE_NAMESPACE, "exec", "-i", "probe", "--", "python3", "-u", "-", *args]

    def signal_probe(self, file):
        self.k("-n", PROBE_NAMESPACE, "exec", "probe", "--", "touch", file)

    def pods(self):
        items = self.get("pods", SYSTEM, "-l", MANAGER_SELECTOR)["items"]
        return [{"name": p["metadata"]["name"], "uid": p["metadata"]["uid"], "ip": p.get("status", {}).get("podIP"),
                 "deleting": bool(p["metadata"].get("deletionTimestamp")),
                 "ready": any(c["type"] == "Ready" and c["status"] == "True"
                              for c in p.get("status", {}).get("conditions", [])),
                 "images": {c["name"]: c.get("imageID") for c in p.get("status", {}).get("containerStatuses", [])}}
                for p in sorted(items, key=lambda item: item["metadata"]["name"])]

    def wait_ready(self, logs, result, replaced):
        deadline = time.monotonic() + 240
        original = {pod["uid"] for pod in result["before"]} if result else set()
        last = None
        while time.monotonic() < deadline:
            deployment = self.get("deployment", SYSTEM, "sandbox-manager")
            beginning = time.time()
            pods = self.pods()
            ending = time.time()
            uids = {pod["uid"] for pod in pods}
            ready = all(pod["ready"] and not pod["deleting"] for pod in pods)
            count = deployment["spec"]["replicas"]
            stable = ready and len(pods) == count and uids.isdisjoint(replaced)
            if result is not None:
                if pods != last:
                    result["timeline"].append({"time": ending, "pods": pods})
                    last = pods
                if not stable and (uids != original or any(p["deleting"] for p in pods)):
                    result["transition"].append([beginning, ending])
            if logs:
                logs.follow(pods)
            status = deployment["status"]
            if (stable and status.get("observedGeneration", 0) >= deployment["metadata"]["generation"]
                    and status.get("updatedReplicas", 0) == status.get("availableReplicas", 0) == count):
                return pods
            time.sleep(1)
        raise RuntimeError("Manager did not recover before deadline")

    def evict_receiving_pod(self, logs, before, rid, path):
        deadline = time.monotonic() + CREATE_TIMEOUT
        while time.monotonic() < deadline:
            _, _, waiting, _, _ = analyze_logs(logs.snapshot())
            matches = [pod for pod in before if rid in waiting.get(pod["uid"], ())]
            if any(row.get("id") == rid for row in read_rows(path)) or len(matches) > 1:
                break
            if matches:
                pod = matches[0]
                name, uid = pod["name"], pod["uid"]
                body = {"apiVersion": "policy/v1", "kind": "Eviction", "metadata": {"name": name, "namespace": SYSTEM},
                        "deleteOptions": {"preconditions": {"uid": uid}}}
                started = time.time()
                self.k("create", "--raw", f"/api/v1/namespaces/{SYSTEM}/pods/{name}/eviction", "-f", "-",
                       data=json.dumps(body))
                return uid, started
            time.sleep(0.1)
        raise RuntimeError("No unique old Pod was observed waiting on the in-flight Create")

    def scenario(self, name):
        before = self.wait_ready(None, None, set())
        original = {pod["uid"] for pod in before}
        result = {"before": before, "timeline": [], "transition": []}
        self.report["scenarios"][name] = result
        logs = PodLogs(self.kubectl)
        path, stem = self.directory / (name + ".jsonl"), "/tmp/manager-disruption-" + name
        eviction_id = uuid4().hex if name == "eviction" else ""
        replaced, new_uids = set(), set()
        with path.open("w") as output, (self.directory / (name + ".stderr")).open("w") as errors:
            probe = subprocess.Popen(self.probe_command("run", stem, json.dumps(self.expected), eviction_id),
                                     stdin=subprocess.PIPE, stdout=output, stderr=errors, text=True)
            try:
                logs.follow(before)
                probe.stdin.write(Path(__file__).read_text())
                probe.stdin.close()
                time.sleep(STEADY)
                baseline = read_rows(path)
                if len(baseline) < STEADY * LIST_QPS // 2 or any("error" in row for row in baseline):
                    raise RuntimeError("List baseline did not pass")
                if name == "rollout":
                    result["started"] = time.time()
                    patch = {"spec": {"template": {"metadata": {"annotations": {"test.openkruise.io/rollout": uuid4().hex}}}}}
                    self.k("-n", SYSTEM, "patch", "deployment", "sandbox-manager", "--type=merge", "-p", json.dumps(patch))
                    replaced.update(original)
                    self.signal_probe(stem + ".create")
                else:
                    self.signal_probe(stem + ".create")
                    uid, result["started"] = self.evict_receiving_pod(logs, before, eviction_id, path)
                    result["eviction"] = {"uid": uid, "request_id": eviction_id}
                    replaced.add(uid)
                after = self.wait_ready(logs, result, replaced)
                result["after"] = after
                result["recovered"] = time.time()
                new_uids = {pod["uid"] for step in result["timeline"] for pod in step["pods"] if pod["ready"]} - original
                time.sleep(STEADY)
                deadline = time.monotonic() + 24
                while time.monotonic() < deadline:
                    if set(list_coverage(read_rows(path), logs.snapshot(), new_uids)) == new_uids:
                        break
                    time.sleep(1)
            finally:
                try:
                    self.signal_probe(stem + ".stop")
                    probe.wait(timeout=CREATE_TIMEOUT + 5)
                finally:
                    if probe.poll() is None:
                        probe.kill()
                        probe.wait()
                    logs.stop()
                    (self.directory / (name + ".drain.json")).write_text(json.dumps(logs.rows, indent=2) + "\n")
                    result["probe_exit_code"] = probe.returncode
        self.verify_scenario(name, result, read_rows(path), logs.rows, replaced, new_uids)

    def verify_scenario(self, name, result, rows, logs, replaced, new_uids):
        successes, resources, _, cold_waits, drain = analyze_logs(logs)
        lists = [row for row in rows if row["kind"] == "list"]
        creates = [row for row in rows if row["kind"] == "create"]
        failures = [row["id"] for row in lists + creates if "error" in row]
        duplicates = {row["id"] for row in creates if len(resources[row["id"]]) > 1 or successes[row["id"]] > 1}
        schedules = [row["worker"] for row in rows if row["kind"] == "schedule"]
        missed = sum(row.get("missed", 0) for row in rows)
        switch = [row for row in lists if result["started"] <= row["sent"] <= result["recovered"]]
        recovery = [row for row in lists if row["sent"] > result["recovered"]]
        covered = list_coverage(rows, logs, new_uids)
        completed = [row for row in creates if "error" not in row and row["id"] in cold_waits
                     and resources[row["id"]] == {row["resource"]}
                     and successes[row["id"]] == 1]
        crossed = [row["id"] for row in completed if any(row["sent"] <= start <= end <= row["finished"]
                                                         for start, end in result["transition"])]
        drained = [row["id"] for row in completed if drain[row["id"]] & replaced]
        result.update(list_requests=len(lists), switch_list_requests=len(switch), recovery_list_requests=len(recovery),
                      create_requests=len(creates), failures=failures, missed_list_slots=missed,
                      new_pod_list_coverage=covered, new_pod_uids=sorted(new_uids),
                      duplicate_creates=sorted(duplicates), transition_creates=crossed, drained_creates=drained)
        if failures or duplicates:
            raise RuntimeError(f"{name}: request failures or duplicate Create writes")
        # Even one missed slot leaves a gap in the offered load, so the drill cannot establish zero loss.
        if result["probe_exit_code"] != 0 or missed or sorted(schedules) != list(range(LIST_WORKERS)):
            raise RuntimeError(f"{name}: incomplete probe schedule")
        if len(switch) < 2 or len(recovery) < STEADY * LIST_QPS // 2 or not new_uids or set(covered) != new_uids:
            raise RuntimeError(f"{name}: insufficient List coverage through the Service")
        if len(creates) != len(completed) or not (crossed if name == "rollout" else drained):
            raise RuntimeError(f"{name}: insufficient cold Create evidence")
        result["passed"] = True

    def audit_creates(self):
        sandboxes = self.get("sandboxes.agents.kruise.io", CREATE_TEAM)["items"]
        actual = defaultdict(list)
        for obj in sandboxes:
            meta = obj["metadata"]
            request_id = (meta.get("annotations") or {}).get("disruption-request")
            name = meta["name"]
            public_id = (meta.get("labels") or {}).get("agents.kruise.io/sandbox-id") or f"{CREATE_TEAM}--{name}"
            actual[request_id].append((f"{CREATE_TEAM}/{name}", public_id))
        expected = {row["id"]: [(row["resource"], row["sandbox_id"])]
                    for name in self.report["scenarios"] for row in read_rows(self.directory / (name + ".jsonl"))
                    if row["kind"] == "create"}
        self.report["audited_creates"] = len(sandboxes)
        if expected != actual:
            raise RuntimeError("Create responses do not reconcile to one Sandbox each")
        self.verify_fake_pods(CREATE_TEAM, len(expected))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", default="kind-manager-disruption")
    parser.add_argument("--report-dir", type=Path, required=True)
    parser.add_argument("--probe-image", required=True)
    parser.add_argument("--source-sha", required=True)
    args = parser.parse_args()
    args.report_dir.mkdir(parents=True, exist_ok=True)
    drill = Drill(args.context, args.report_dir, args.probe_image, args.source_sha)
    try:
        drill.setup()
        for name in ("rollout", "eviction"):
            drill.scenario(name)
        drill.audit_creates()
        drill.report["passed"] = True
    except Exception as error:
        drill.report["error"] = str(error)
        raise
    finally:
        report = args.report_dir / "report.json"
        report.write_text(json.dumps(drill.report, indent=2) + "\n")
        print(report)


if __name__ == "__main__":
    if sys.argv[1:2] == ["seed"]:
        seed_probe(json.loads(sys.argv[2]))
    elif sys.argv[1:2] == ["run"]:
        run_probe(sys.argv[2], json.loads(sys.argv[3]), sys.argv[4])
    else:
        main()
