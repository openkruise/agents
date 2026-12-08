# test_commands_run.py
import importlib.metadata
import threading

import pytest
from e2b import PtySize
from e2b.sandbox.commands.command_handle import CommandExitException
from e2b_code_interpreter import Sandbox
from packaging.version import Version

# e2b 2.58.0 added commands.stream_input and pty.stream_input. Both send input
# over one client-streaming process.Process/StreamInput RPC. Only the E2B SDK
# latest suite installs e2b 2.58.0 or later, so the pull-request e2b suites
# (pinned to older e2b) skip these cases.
STREAM_INPUT_MIN_E2B_VERSION = Version("2.58.0")
requires_stream_input = pytest.mark.skipif(
    Version(importlib.metadata.version("e2b")) < STREAM_INPUT_MIN_E2B_VERSION,
    reason=f"stream_input requires e2b >= {STREAM_INPUT_MIN_E2B_VERSION}",
)
STREAM_INPUT_WAIT_SECONDS = 30


def execute_shell_command(s: Sandbox, command: str, expect_stdout: list[str] = None, expect_stderr: list[str] = None):
    """
    Execute shell commands inside the sandbox

    Args:
        s: Sandbox instance
        command: Shell command to execute
        expect_stdout: Expected stdout lines
        expect_stderr: Expected stderr lines
    """
    # Execute shell command inside the sandbox
    result = s.commands.run(command)

    if result.error:
        raise Exception(result.error)

    if expect_stdout is not None:
        # Fix: Convert stdout string to list for comparison
        actual_stdout = [result.stdout] if result.stdout else []
        assert actual_stdout == expect_stdout

    if expect_stderr is not None:
        # Fix: Convert stderr string to list for comparison
        actual_stderr = [result.stderr] if result.stderr else []
        assert actual_stderr == expect_stderr

    return result


def test_commands_run(sandbox_context, config):
    """Test basic shell command execution"""
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=30,
        metadata={"test_case": "test_commands_run"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    # Test simple echo command
    execute_shell_command(sbx, "echo 'hello world'", ["hello world\n"])

    # Test pwd command
    result = execute_shell_command(sbx, "pwd")
    assert "/home/user" in result.stdout  # Fix: result.stdout is string

    # Test ls command in empty directory
    execute_shell_command(sbx, "ls", [])  # Should have no output

    # Test file creation and listing
    execute_shell_command(sbx, "touch test_file.txt")
    result = execute_shell_command(sbx, "ls")
    assert "test_file.txt" in result.stdout  # Fix: Check content in stdout string

    # Test directory creation
    execute_shell_command(sbx, "mkdir test_dir")
    execute_shell_command(sbx, "ls -la | grep test_dir")  # Just check it doesn't error


def test_commands_run_error_handling(sandbox_context, config):
    """Test error handling for invalid commands"""
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=30,
        metadata={"test_case": "test_commands_run_error_handling"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    # Test non-existent command - should catch CommandExitException
    try:
        sbx.commands.run("nonexistentcommand12345")
        assert False, "Should have raised CommandExitException"
    except CommandExitException as e:
        assert e.exit_code == 127
        assert "command not found" in e.stderr

    # Test command with stderr output
    try:
        sbx.commands.run("ls /nonexistent_directory")
        assert False, "Should have raised CommandExitException"
    except CommandExitException as e:
        assert e.exit_code != 0
        assert len(e.stderr) > 0


def test_commands_background_execution(sandbox_context, config):
    """Test background command execution and killing"""
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=30,
        metadata={"test_case": "test_commands_background_execution"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    # Keep the process alive until kill(). A short sleep + full stream drain races
    # natural exit: SendSignal then fails with "os: process already finished".
    command = sbx.commands.run('echo start; sleep 60; echo end', background=True)

    stdout_output = []
    stderr_output = []
    saw_start = False

    for stdout, stderr, _ in command:
        if stdout:
            stdout_output.append(stdout)
            if "start" in stdout:
                saw_start = True
                break
        if stderr:
            stderr_output.append(stderr)

    assert saw_start, "expected background command to emit start before kill"
    assert command.kill(), "expected kill() to succeed while the process is still running"


def test_commands_realtime_callbacks(sandbox_context, config):
    """Test real-time output callbacks"""
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=30,
        metadata={"test_case": "test_commands_realtime_callbacks"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    stdout_lines = []
    stderr_lines = []

    # Execute command with real-time callbacks
    sbx.commands.run(
        'echo hello; echo error >&2',
        on_stdout=lambda data: stdout_lines.append(data),
        on_stderr=lambda data: stderr_lines.append(data)
    )

    assert len(stdout_lines) > 0
    assert "hello" in "".join(stdout_lines)
    assert len(stderr_lines) > 0
    assert "error" in "".join(stderr_lines)


@requires_stream_input
def test_commands_stream_input(sandbox_context, config):
    """Test streaming stdin to a running command over one StreamInput RPC.

    The input stream sends each line only after the command echoes the line
    before it. If the data plane held the request body until the stream ended,
    the first line would not reach the command and the test would fail.
    """
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=180,
        metadata={"test_case": "test_commands_stream_input"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    lines = ["first", "second", "third"]
    # Request stdin explicitly: envd 0.3.0 and later close stdin unless the
    # start request asks for it. The loop exits after the third line, so the
    # test does not call close_stdin, which envd before 0.5.2 does not support.
    command = sbx.commands.run(
        'for _ in 1 2 3; do IFS= read -r line; echo "got:$line"; done',
        background=True,
        stdin=True,
        # The waits below bound the test. Without a command deadline, missing
        # input fails the output checks instead of a command timeout.
        timeout=0,
    )

    stdout = []
    stdout_changed = threading.Condition()

    def on_stdout(data: str):
        with stdout_changed:
            stdout.append(data)
            stdout_changed.notify_all()

    outcome = {}

    def wait_for_exit():
        try:
            outcome["result"] = command.wait(on_stdout=on_stdout)
        except Exception as error:  # reported by the assertions below
            outcome["error"] = error

    reader = threading.Thread(target=wait_for_exit, daemon=True)
    reader.start()

    missing_echo = []

    def input_chunks():
        for line in lines:
            yield f"{line}\n"
            echo = f"got:{line}\n"
            with stdout_changed:
                if not stdout_changed.wait_for(
                    lambda: echo in "".join(stdout),
                    timeout=STREAM_INPUT_WAIT_SECONDS,
                ):
                    missing_echo.append(echo)
                    return

    # Each line waits at most STREAM_INPUT_WAIT_SECONDS, so the SDK default
    # of 60 seconds is too short for the worst case. The extra wait covers
    # the acknowledgement after the last line.
    sbx.commands.stream_input(
        command.pid,
        input_chunks(),
        timeout=(len(lines) + 1) * STREAM_INPUT_WAIT_SECONDS,
    )
    reader.join(timeout=STREAM_INPUT_WAIT_SECONDS)

    assert "error" not in outcome, f"command failed: {outcome.get('error')!r}"
    assert not missing_echo, (
        f"{missing_echo[0]!r} did not arrive within {STREAM_INPUT_WAIT_SECONDS}s; "
        f"the data plane may hold the StreamInput request body, stdout: {''.join(stdout)!r}"
    )
    assert "result" in outcome, f"command did not exit, stdout: {''.join(stdout)!r}"
    assert outcome["result"].stdout == "".join(f"got:{line}\n" for line in lines)


@requires_stream_input
def test_pty_stream_input(sandbox_context, config):
    """Test streaming keystrokes to a PTY over one StreamInput RPC"""
    sbx: Sandbox = sandbox_context.add(Sandbox.create(
        template=config.templates.code_interpreter,
        timeout=60,
        metadata={"test_case": "test_pty_stream_input"},
        headers={
            "x-request-id": sandbox_context.request_id
        }
    ))

    terminal = sbx.pty.create(PtySize(rows=24, cols=80), timeout=30)
    # The shell computes the marker, so the terminal echo of the typed command
    # does not contain it.
    sbx.pty.stream_input(terminal.pid, [b'echo "pty-$((6 * 7))-ok"\n', b"exit\n"])

    output = bytearray()
    # wait() raises CommandExitException if the shell exits with a non-zero code.
    terminal.wait(on_pty=output.extend)

    assert b"pty-42-ok" in output
