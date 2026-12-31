#!/usr/bin/env python3
"""OKA rollout reconciler for Agent Lightning.

Maps each Agent Lightning rollout to "claim a sandbox -> inject env -> run the
harness -> judge completion by exit code -> release the sandbox". It talks to the
Agent Lightning API gateway over HTTP and to OpenKruise Agents sandboxes through
the E2B-compatible SDK. It does NOT modify any upstream Agent Lightning source.

Required environment:
  E2B_DOMAIN       E2B protocol domain of your OpenKruise Agents deployment
  E2B_API_KEY      E2B admin API key (trusted control side; never put it in a sandbox)
  SSL_CERT_FILE    merged CA bundle (system CA + sandbox ingress CA)
  AGL_KEY          Agent Lightning gateway bearer key
  AGL_GW_AGENT     gateway URL reachable FROM INSIDE the sandbox (not 127.0.0.1)

Optional environment:
  AGL_GW_LOCAL     gateway URL the controller itself uses (default http://127.0.0.1:8181)
  AGL_CODE_DIR     directory holding calc_agent.py / eval_utils.py (default ./agent_code)
  AGL_PIP_INDEX    PyPI index used to install harness deps in the sandbox
                   (default https://pypi.org/simple/)

Usage:
  python oka_reconciler.py --pool rl-agent --workers 8
"""
import argparse
import json
import os
import sys
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor

GW_LOCAL = os.environ.get("AGL_GW_LOCAL", "http://127.0.0.1:8181")
GW_AGENT = os.environ.get("AGL_GW_AGENT", "")
KEY = os.environ.get("AGL_KEY", "").strip()
CODE_DIR = os.environ.get("AGL_CODE_DIR", os.path.join(os.path.dirname(__file__), "agent_code"))
PIP_INDEX = os.environ.get("AGL_PIP_INDEX", "https://pypi.org/simple/")
DEPS = (
    f"/opt/venv/bin/pip install -q -i {PIP_INDEX} "
    "openai httpx sympy autogen-agentchat 'autogen-ext[openai]' 'mcp>=1.10,<2' mcp-server-calculator"
)


def log(msg):
    print(time.strftime("[%H:%M:%S] ") + msg, flush=True)


def gw(method, path, body=None):
    req = urllib.request.Request(
        GW_LOCAL + path,
        data=json.dumps(body).encode() if body is not None else None,
        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"},
        method=method,
    )
    with urllib.request.urlopen(req, timeout=20) as r:
        return json.load(r) if r.status != 204 else None


def patch_state(rid, state, error=None):
    status = {"state": state}
    if error:
        status["error_message"] = error[:500]
    gw("PATCH", f"/api/rollouts/{rid}", {"status": status})
    log(f"rollout {rid[:8]} -> {state}" + (f" ({error[:120]})" if error else ""))


def run_rollout(r, pool):
    rid = r["rollout_id"]
    inp = r["input"]
    cfg_timeout = (r.get("config") or {}).get("timeout_seconds", 300)
    mode = "train" if r.get("is_train", True) else "val"
    base = f"{GW_AGENT}/proxy/rollout/{rid}/attempt/0/mode/{mode}/openai/v1"
    event_url = f"{GW_AGENT}/api/rollouts/{rid}/attempt/0/events"
    sbx = None
    t0 = time.time()
    # Trajectory-level deadline covering dep install + harness run, matching the
    # trainer's rollout_timeout semantics. On expiry kill the sandbox, not just the command.
    deadline = t0 + cfg_timeout

    def remaining():
        left = deadline - time.time()
        if left <= 0:
            raise TimeoutError(f"rollout deadline {cfg_timeout}s exceeded")
        return int(left) + 1

    try:
        patch_state(rid, "running")
        sbx = Sandbox.create(
            template=pool,
            timeout=cfg_timeout + 180,
            request_timeout=180,
            metadata={"rollout_id": rid, "attempt_id": "0"},
        )
        log(f"claimed sandbox {sbx.sandbox_id} ({time.time()-t0:.2f}s)")
        remaining()
        sbx.commands.run("mkdir -p /tmp/agl && chmod 777 /tmp/agl", user="root", timeout=30)
        # Inject env through a file, NOT create(envs=): envs are written verbatim into
        # the Sandbox CR annotation. The gateway key must not leak into CR annotations.
        envfile = (
            f"export AGL_OPENAI_BASE_URL='{base}'\n"
            f"export AGL_EVENT_URL='{event_url}'\n"
            f"export AGL_KEY='{KEY}'\n"
            f"export QUESTION={json.dumps(str(inp['question']))}\n"
            f"export RESULT={json.dumps(str(inp['result']))}\n"
        )
        sbx.files.write("/tmp/agl_env.sh", envfile)
        for name in ("calc_agent.py", "eval_utils.py"):
            sbx.files.write(f"/tmp/agl/{name}", open(os.path.join(CODE_DIR, name)).read())
        sbx.commands.run("chmod 600 /tmp/agl_env.sh", user="root", timeout=30)
        inst = sbx.commands.run(DEPS, user="root", timeout=min(240, remaining()))
        if inst.exit_code != 0:
            raise RuntimeError(f"dep install exit {inst.exit_code}: {inst.stderr[-300:]}")
        log(f"deps installed ({time.time()-t0:.1f}s cumulative)")
        remaining()
        # The root session of commands.run does not inherit the image venv on PATH;
        # the harness spawns bare-name subprocesses (e.g. MCP calculator uses `python`),
        # so prepend the venv explicitly. background + wait() collects the exit code.
        handle = sbx.commands.run(
            "bash -c 'export PATH=/opt/venv/bin:$PATH; set -a; . /tmp/agl_env.sh; set +a; "
            'cd /tmp/agl; echo "SBX_HOST=$(hostname) SBX_IP=$(hostname -i 2>/dev/null || echo unknown)"; '
            "/opt/venv/bin/python calc_agent.py'",
            background=True,
            user="root",
            timeout=remaining(),
        )
        result = handle.wait()
        out = (result.stdout or "") + (result.stderr or "")
        for line in out.splitlines():
            if line.startswith("SBX_HOST="):
                log("execution evidence: " + line)
        if time.time() > deadline:
            raise TimeoutError(f"rollout deadline {cfg_timeout}s exceeded after agent exit")
        if result.exit_code != 0:
            raise RuntimeError(f"agent exit {result.exit_code}: {out[-300:]}")
        patch_state(rid, "succeeded")
        log(f"rollout {rid[:8]} done in {time.time()-t0:.1f}s")
    except Exception as e:
        try:
            patch_state(rid, "failed", error=str(e))
        except Exception as e2:
            log(f"patch failed error: {e2}")
    finally:
        if sbx is not None:
            try:
                sbx.kill()
                log(f"sandbox {sbx.sandbox_id} killed (explicit release)")
            except Exception as e:
                log(f"kill error (TTL fallback reclaim): {e}")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--pool", default="rl-agent", help="SandboxSet pool name to claim from")
    ap.add_argument("--workers", type=int, default=8, help="concurrent rollouts; match pool capacity")
    ap.add_argument("--once", action="store_true", help="process the current queued batch then exit")
    args = ap.parse_args()

    missing = [k for k in ("E2B_DOMAIN", "E2B_API_KEY", "AGL_KEY", "AGL_GW_AGENT") if not os.environ.get(k)]
    if missing:
        sys.exit("missing required env: " + ", ".join(missing))

    global Sandbox
    from e2b import Sandbox  # runtime dep; imported after --help so help works without it

    log(f"OKA reconciler started (pool={args.pool}, once={args.once}, workers={args.workers})")
    # Concurrency must match pool capacity: serial processing makes rollouts queue
    # past the trainer's rollout_timeout, timed-out samples get reward 0, the group
    # loses variance and the gradient collapses to zero.
    with ThreadPoolExecutor(max_workers=args.workers) as ex:
        while True:
            try:
                rs = gw("GET", "/api/rollouts?state_in=queuing")
            except Exception as e:
                log(f"poll error: {e}")
                rs = []
            for r in rs:
                ex.submit(run_rollout, r, args.pool)
            if args.once:
                break
            time.sleep(5)


if __name__ == "__main__":
    main()