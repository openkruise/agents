"""Hermes execution environment backed by an OpenKruise Agents sandbox.

Commands, file tools and code execution run inside the sandbox; Hermes' own memory,
sessions and model credentials stay on the host.
"""

from __future__ import annotations

import contextlib
import logging
import os
import shlex
import threading
import time
from pathlib import Path, PurePosixPath

from e2b import Sandbox
from e2b.exceptions import SandboxNotFoundException
from e2b.sandbox.commands.command_handle import CommandExitException
from e2b.sandbox.sandbox_api import SandboxQuery

# Hermes ships these modules under two layouts; support both.
try:
    from terminal_backends.environment import BaseEnvironment
    from terminal_backends.file_sync import (
        FileSyncManager,
        iter_sync_files,
        quoted_mkdir_command,
        quoted_rm_command,
        unique_parent_dirs,
    )
except ImportError:
    from tools.environments.base import BaseEnvironment
    from tools.environments.file_sync import (
        FileSyncManager,
        iter_sync_files,
        quoted_mkdir_command,
        quoted_rm_command,
        unique_parent_dirs,
    )

from .process_handle import StreamingProcessHandle

logger = logging.getLogger(__name__)

_BACKEND = "openkruise_agent_sandbox"
_META_BACKEND = "hermes_backend"
_META_TASK = "hermes_task_id"


class OpenKruiseSandboxEnvironment(BaseEnvironment):
    """Spawn-per-call backend over the E2B-compatible sandbox API.

    Shell state lives in files the base class writes inside the sandbox, so a sandbox that
    was paused between commands resumes with its cwd and exported variables intact.
    """

    # stdin is staged as a file: the sandbox's envd reports a version below the SDK's
    # native-stdin gate, so send_stdin/close_stdin is not available through the public API.
    _stdin_mode = "payload"
    _sudo_askpass_runtime_checked = True

    def __init__(self, *, template: str, cwd: str, timeout: int, task_id: str = "default",
                 persistent: bool = True, user: str | None = None, ttl: int = 3600,
                 never_timeout: bool = True,
                 api_key: str | None = None, domain: str | None = None, **kwargs):
        super().__init__(cwd=cwd, timeout=timeout)
        self._template = template
        self._task_id = task_id
        self._persistent = persistent
        self._user = user or None
        self._ttl = ttl
        self._never_timeout = never_timeout
        self._api_key = api_key
        self._domain = domain
        # Reentrant: _before_execute holds it across _ensure_sandbox_ready, which may
        # recreate the sandbox and re-run init_session -> _run_bash on the same thread.
        self._lock = threading.RLock()
        self._sandbox = None
        self._sandbox_id = None
        self._remote_home = "/root"

        self._sandbox = self._attach_or_create()
        self._resolve_home(cwd)
        self._sync_manager = FileSyncManager(
            get_files_fn=lambda: iter_sync_files(f"{self._remote_home}/.hermes"),
            upload_fn=self._upload,
            delete_fn=self._delete,
            bulk_upload_fn=self._bulk_upload,
            bulk_download_fn=self._bulk_download,
        )
        self._sync_manager.sync(force=True)
        self.init_session()

    # --- connection ---

    @property
    def _conn_opts(self) -> dict:
        opts: dict = {}
        if self._api_key:
            opts["api_key"] = self._api_key
        if self._domain:
            opts["domain"] = self._domain
        return opts

    def _meta(self) -> dict:
        return {_META_BACKEND: _BACKEND, _META_TASK: self._task_id}

    def _attach_or_create(self):
        if self._persistent:
            try:
                paginator = Sandbox.list(query=SandboxQuery(metadata=self._meta()),
                                         **self._conn_opts)
                matches = []
                while paginator.has_next:
                    matches.extend(paginator.next_items())
            except Exception as exc:
                logger.warning("openkruise: sandbox lookup failed for task %s: %s",
                               self._task_id, exc)
                # A failed lookup does not prove no sandbox exists; creating one would orphan it.
                raise
            if matches:
                if len(matches) > 1:
                    # An orphan is never reclaimed under never-timeout, so it keeps billing.
                    logger.warning("openkruise: task %s matched %d sandboxes; attaching %s, "
                                   "extras need manual deletion: %s",
                                   self._task_id, len(matches), matches[0].sandbox_id,
                                   ", ".join(s.sandbox_id for s in matches[1:]))
                try:
                    return self._connect(matches[0].sandbox_id)
                except SandboxNotFoundException:
                    # Reclaimed between list and connect, so a fresh sandbox is correct.
                    pass
                except Exception:
                    # Creating a second sandbox here would orphan this one, which never-timeout never reclaims.
                    raise
        return self._create()

    def _connect(self, sandbox_id: str):
        # connect() resumes a paused sandbox; there is no separate resume call.
        # A transition that is still settling can reject connect-resume (400/500); the
        # gateway wake path returns 503. Retry those instead of failing the whole call.
        for attempt in range(3):
            try:
                sandbox = Sandbox.connect(sandbox_id, timeout=self._ttl, **self._conn_opts)
                self._sandbox_id = sandbox_id
                logger.info("openkruise: attached sandbox %s for task %s", sandbox_id, self._task_id)
                return sandbox
            except SandboxNotFoundException:
                raise
            except Exception as exc:
                if attempt == 2:
                    raise
                logger.warning("openkruise: resume attempt %d for %s failed: %s",
                               attempt + 1, sandbox_id, exc)
                time.sleep(2 * (attempt + 1))

    def _create(self):
        metadata = self._meta()
        # on_timeout defaults to "kill", which would destroy the workspace on TTL expiry.
        # auto_resume arms gateway traffic wake, including for never-timeout sandboxes
        # paused by cleanup(); the gateway merges concurrent resumes into one operation.
        opts: dict = {"lifecycle": {"on_timeout": "pause", "auto_resume": True}}
        if self._never_timeout:
            # Platform idle timer off; suspension is driven by cleanup().
            metadata["e2b.agents.kruise.io/never-timeout"] = "true"
        try:
            sandbox = Sandbox.create(template=self._template, timeout=self._ttl,
                                     metadata=metadata, request_timeout=300,
                                     **opts, **self._conn_opts)
        except Exception:
            # The server may have created the sandbox before the response was lost.
            sandbox = self._adopt_created()
            if sandbox is None:
                raise
        self._sandbox_id = sandbox.sandbox_id
        logger.info("openkruise: created sandbox %s for task %s", self._sandbox_id, self._task_id)
        return sandbox

    def _adopt_created(self):
        try:
            paginator = Sandbox.list(query=SandboxQuery(metadata=self._meta()),
                                     **self._conn_opts)
            while paginator.has_next:
                for item in paginator.next_items():
                    return self._connect(item.sandbox_id)
        except Exception as exc:
            logger.warning("openkruise: recovery lookup failed for task %s: %s",
                           self._task_id, exc)
        return None

    def _resolve_home(self, cwd: str) -> None:
        with contextlib.suppress(Exception):
            home = self._exec("echo $HOME").strip()
            if home:
                self._remote_home = home
                if cwd in {"~", ""}:
                    self.cwd = home

    def _exec(self, cmd: str, *, timeout: int = 120) -> str:
        try:
            result = self._sandbox.commands.run(cmd, timeout=timeout, user=self._user)
            return result.stdout or ""
        except CommandExitException as exc:
            detail = (exc.stderr or exc.stdout or "").strip()[:200]
            raise RuntimeError(f"sandbox command failed ({exc.exit_code}): {detail}") from exc

    # --- liveness ---

    def _ensure_sandbox_ready(self) -> None:
        if self._sandbox is None:
            self._recreate()
            return
        try:
            info = self._sandbox.get_info()
        except SandboxNotFoundException:
            self._recreate()
            return
        except Exception as exc:
            logger.warning("openkruise: liveness probe failed: %s", exc)
            return
        if str(getattr(info, "state", "")).lower() == "paused":
            self._sandbox = self._connect(self._sandbox_id)

    def _recreate(self) -> None:
        logger.warning("openkruise: sandbox for task %s is gone; recreating", self._task_id)
        # Reuse any sandbox that still carries this task's metadata before creating another.
        self._sandbox = self._attach_or_create()
        self._resolve_home(self.cwd)
        self._mark_recreated()
        self.init_session()

    def _before_execute(self) -> None:
        with self._lock:
            self._ensure_sandbox_ready()
        self._sync_manager.sync()

    # --- execution ---

    def _run_bash(self, cmd_string: str, *, login: bool = False, timeout: int = 120,
                  stdin_data: str | None = None):
        with self._lock:
            sandbox = self._sandbox
        if sandbox is None:
            raise RuntimeError("openkruise: sandbox is gone; the next command will recreate it")

        staged = None
        command = cmd_string
        if stdin_data:
            staged = self._staged_stdin_path()
            sandbox.files.write(staged, stdin_data.encode("utf-8", "surrogateescape"),
                                user=self._user)
            # files.write takes no mode argument, and chmod only succeeds as the file's
            # owner or root — so it runs through the same identity as the write.
            self._exec(f"chmod 600 {shlex.quote(staged)}")
            command = self._redirect_stdin_from_file(cmd_string, staged)

        # The SDK always spawns /bin/bash -l -c, so the requested login semantics are
        # expressed by an inner bash instead.
        shell_cmd = f"bash {'-l ' if login else ''}-c {shlex.quote(command)}"
        try:
            handle = sandbox.commands.run(shell_cmd, background=True,
                                          timeout=timeout or self.timeout, user=self._user)
        except Exception:
            if staged:
                with contextlib.suppress(Exception):
                    sandbox.files.remove(staged, user=self._user)
            raise
        return StreamingProcessHandle(handle)

    def cleanup(self, *, force_remove: bool = False) -> None:
        with self._lock:
            if self._sandbox is None:
                return
            try:
                self._sync_manager.sync_back()
            except Exception as exc:
                logger.warning("openkruise: sync_back failed: %s", exc)
            sandbox, sid = self._sandbox, self._sandbox_id
            try:
                if force_remove or not self._persistent:
                    sandbox.kill()
                    logger.info("openkruise: killed sandbox %s", sid)
                elif self._never_timeout:
                    self._suspend(sandbox, sid)
                else:
                    # Platform pauses on TTL; pausing here too would leave the original
                    # TTL running against an already-paused sandbox.
                    logger.info("openkruise: detached sandbox %s; platform idle pause applies", sid)
            except Exception as exc:
                # Keep the handle so a later cleanup can retry, and name the id: a sandbox
                # left Running under never-timeout has no deadline and keeps billing.
                logger.error("openkruise: cleanup failed for sandbox %s: %s; reclaim it manually",
                             sid, exc)
                return
            self._sandbox = None

    def _suspend(self, sandbox, sid: str) -> None:
        # Retry transient failures; a transition that is still settling can reject pause.
        for attempt in range(3):
            try:
                sandbox.pause()
                logger.info("openkruise: paused sandbox %s", sid)
                return
            except SandboxNotFoundException:
                logger.info("openkruise: sandbox %s already reclaimed", sid)
                return
            except Exception as exc:
                logger.warning("openkruise: pause attempt %d for %s failed: %s",
                               attempt + 1, sid, exc)
                if attempt < 2:
                    time.sleep(2 * (attempt + 1))
        raise RuntimeError(f"pause failed after 3 attempts for sandbox {sid}")

    # --- file transport for FileSyncManager ---

    def _upload(self, host_path: str, remote_path: str) -> None:
        parent = str(PurePosixPath(remote_path).parent)
        self._exec(quoted_mkdir_command([parent]))
        self._sandbox.files.write(remote_path, Path(host_path).read_bytes(), user=self._user)

    def _bulk_upload(self, files: list[tuple[str, str]]) -> None:
        if not files:
            return
        parents = unique_parent_dirs(files)
        if parents:
            self._exec(quoted_mkdir_command(parents))
        self._sandbox.files.write_files(
            [{"path": remote, "data": Path(host).read_bytes()} for host, remote in files],
            user=self._user,
        )

    def _bulk_download(self, dest: Path) -> None:
        rel_base = f"{self._remote_home}/.hermes".lstrip("/")
        remote_tar = f"/tmp/.hermes_sync.{os.getpid()}.tar"
        # Live sockets cannot be archived and must not fail the download.
        self._exec(f"tar cf {shlex.quote(remote_tar)} --exclude='*.sock' -C / {shlex.quote(rel_base)}")
        try:
            dest.write_bytes(bytes(self._sandbox.files.read(remote_tar, format="bytes",
                                                            user=self._user)))
        finally:
            with contextlib.suppress(Exception):
                self._exec(f"rm -f {shlex.quote(remote_tar)}")

    def _delete(self, remote_paths: list[str]) -> None:
        self._exec(quoted_rm_command(remote_paths))
