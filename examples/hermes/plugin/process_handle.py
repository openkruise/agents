"""ProcessHandle adapter that streams sandbox output while the command is still running.

Hermes' own ``_ThreadedProcessHandle`` writes the pipe only after its blocking ``exec_fn``
returns, so a timed-out command yields no partial output and ``yield_handler`` never fires.
The E2B SDK delivers output incrementally through ``wait(on_stdout=..., on_stderr=...)``,
which this adapter forwards to the pipe as it arrives.
"""

from __future__ import annotations

import os
import threading

from e2b.exceptions import TimeoutException
from e2b.sandbox.commands.command_handle import CommandExitException


class StreamingProcessHandle:
    """Satisfies Hermes' ``ProcessHandle`` protocol: poll/kill/wait/stdout/returncode.

    The protocol has no ``stderr`` member, so stderr is merged into the same pipe.
    """

    def __init__(self, handle):
        self._handle = handle
        self._done = threading.Event()
        self._returncode: int | None = None
        self.timed_out = False
        read_fd, write_fd = os.pipe()
        # A real fileno is required: the base class drains via select, not by iterating to EOF.
        self._stdout = os.fdopen(read_fd, "r", encoding="utf-8-sig", errors="replace")
        self._write_fd = write_fd
        threading.Thread(target=self._worker, daemon=True).start()

    def _emit(self, text: str) -> None:
        if not text:
            return
        try:
            os.write(self._write_fd, text.encode("utf-8", errors="replace"))
        except OSError:
            pass

    def _worker(self) -> None:
        try:
            result = self._handle.wait(on_stdout=self._emit, on_stderr=self._emit)
            self._returncode = result.exit_code
        except CommandExitException as exc:
            self._returncode = exc.exit_code
        except TimeoutException:
            # Chunks received before the deadline are already in the pipe.
            self.timed_out = True
            self._returncode = 124
        except Exception:
            self._returncode = 1
        finally:
            try:
                os.close(self._write_fd)
            except OSError:
                pass
            self._done.set()

    @property
    def stdout(self):
        return self._stdout

    @property
    def returncode(self) -> int | None:
        return self._returncode

    def poll(self) -> int | None:
        return self._returncode if self._done.is_set() else None

    def kill(self) -> None:
        # Kills this command's process only. Stopping the whole sandbox would cost a
        # pause/resume cycle and tear down every other command sharing it.
        try:
            self._handle.kill()
        except Exception:
            pass

    def wait(self, timeout: float | None = None) -> int | None:
        self._done.wait(timeout=timeout)
        return self._returncode
