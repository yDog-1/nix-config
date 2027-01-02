"""Assess stock Pi retry and the disabled role with a synthetic provider only."""

import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile
import time


pi, provider = (str(Path(path).resolve()) for path in sys.argv[1:])
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    home, project = root / "home", root / "project"
    agent = home / ".pi/agent"
    project.mkdir()
    agent.mkdir(parents=True)
    env = {"HOME": str(home), "PATH": os.environ["PATH"], **{
        f"XDG_{name.upper()}_HOME": str(root / name) for name in ("cache", "config", "data", "state")
    }}
    assert subprocess.check_output([pi, "--version"], env=env, cwd=project, text=True).strip() == "1.11.0"
    for scope in (agent, project / ".pi", home / ".config/.pi"):
        ext = scope / "extensions/pi-limits-wait.mjs"
        ext.parent.mkdir(parents=True)
        ext.write_text('throw new Error("unexpected rate-wait discovery");\n')
        (scope / "limits-wait.json").write_text(json.dumps({
            "fallback-models": [{"provider": "rate-fixture", "modelname": "alternate"},
                                {"provider": "alternate-fixture", "modelname": "fixed"}],
            "prefer-the-same-model": True,
        }))
    base = [pi, "-p", "--offline", "--no-session", "--no-approve", "--no-extensions", "--no-mcp",
            "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files",
            "--extension", provider, "--provider", "rate-fixture", "--model", "fixed", "--"]

    def settings(retry, delay=1):
        (agent / "settings.json").write_text(json.dumps({"retry": {
            "enabled": retry, "maxRetries": 1, "baseDelayMs": delay, "maxAgentDelayMs": delay,
            "provider": {"maxRetries": 0},
        }}))

    def run(prompt):
        return subprocess.run([*base, prompt], env=env, cwd=project, capture_output=True,
                              text=True, timeout=10)

    def dispatches(stderr):
        return [line for line in stderr.splitlines() if line.startswith("dispatch ")]

    fixed = "dispatch rate-fixture/fixed"

    # No resource selected, even with ambient fallback config and both
    # alternate identities available. Fixture settings disable stock retries
    # here to isolate the effects of managed resource selection.
    settings(False)
    for prompt, response, error in (("limited", "429 120", "429 Too Many Requests"),
                                    ("revoked", "401 -", "401 Authentication revoked")):
        result = run(prompt)
        assert result.returncode == 1 and not result.stdout, result
        assert f"response {response}" in result.stderr and error in result.stderr, result
        assert dispatches(result.stderr) == [fixed], result
        assert "unexpected rate-wait discovery" not in result.stderr, result

    # Negative control: the stock agent retry is not a managed alternative.
    # Its second dispatch occurs within our 10s test timeout despite the 120s
    # Retry-After being visible through the extension hook.
    settings(True)
    result = run("limited")
    assert result.returncode == 1 and not result.stdout, result
    assert result.stderr.count("response 429 120") == 2, result
    assert dispatches(result.stderr) == [fixed, fixed], result

    # Interrupt the stock backoff, then verify no duplicate request or
    # substitute. The subprocess deadline also guarantees bounded failure.
    settings(True, delay=30000)
    with subprocess.Popen([pi, "--mode", "json", *base[1:], "limited"], env=env, cwd=project,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as proc:
        try:
            deadline = time.monotonic() + 10
            observed = b""
            while b'"type":"auto_retry_start"' not in observed:
                ready, _, _ = select.select([proc.stdout], [], [], max(0, deadline - time.monotonic()))
                assert ready, observed
                chunk = os.read(proc.stdout.fileno(), 4096)
                assert chunk, observed
                observed += chunk
            os.killpg(proc.pid, signal.SIGTERM)
            out, stderr = proc.communicate(timeout=10)
            assert proc.returncode == 128 + signal.SIGTERM, (proc.returncode, out, stderr)
            assert dispatches(stderr.decode()) == [fixed], stderr
            assert (observed + out).count(b'"type":"auto_retry_start"') == 1
        finally:
            if proc.returncode is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.communicate(timeout=10)
