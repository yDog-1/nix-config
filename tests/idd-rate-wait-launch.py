"""Smoke-test the configured implementation command, not upstream retries."""

import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile


snapshot, provider = map(Path, sys.argv[1:])
profile = json.loads((snapshot / "managed.json").read_text())["profiles"]["implementation"]
[extension] = profile["extensions"]
assert Path(extension) == (snapshot / "rate-wait.ts").readlink()
assert Path(profile["executable"]) == (snapshot / "rate-wait-pi").readlink()

with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    home, agent, project = root / "home", root / "ambient-agent", root / "project"
    project.mkdir()
    fallback = {"fallback-models": [{"provider": "fixture", "modelname": "fixed"}],
                "prefer-the-same-model": True}
    for scope in (home / ".config/.pi", agent, project / ".pi", root / ".pi"):
        scope.mkdir(parents=True)
        (scope / "limits-wait.json").write_text(json.dumps(fallback))
    probe = root / "probe.ts"
    probe.write_text(f'import upstream from {json.dumps(extension)};\n'
                     f'import {{ state }} from {json.dumps(str(Path(extension).with_name("state.ts")))};\n' + """
export default function (pi) {
  upstream(pi);
  pi.on("agent_start", () => {
    const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => key.startsWith("PI_LIMITS_WAIT_")));
    process.stderr.write("rate-wait-policy " + JSON.stringify({
      loaded: Boolean(state.extensionApi), waiting: state.waitingEnabled,
      fallback: state.fallbackModels, preferSame: state.preferSameModel,
      settings: JSON.parse(state.settingsSignature), env,
    }) + "\\n");
  });
}
""")
    env = {"HOME": str(home), "PATH": os.environ["PATH"], "PI_CODING_AGENT_DIR": str(agent),
           "PI_LIMITS_WAIT_DEFAULT_WAITING": "false", "PI_LIMITS_WAIT_DISABLE_ALL_WAITING": "true",
           "PI_LIMITS_WAIT_CONTROL_FILE": str(root / "skip"),
           **{f"XDG_{key}_HOME": str(root / key.lower()) for key in ("CONFIG", "CACHE", "DATA", "STATE")}}
    argv = [profile["executable"], "-p", "--no-approve", "--no-extensions", "--no-mcp", "--no-skills",
            "--no-prompt-templates", "--no-themes", "--no-context-files", "--session-dir", str(root / "sessions"),
            "--session-id", "fixture-issue-1", "--name", "fixture/issue#1", "--append-system-prompt",
            str(snapshot / "prompts/implement.md"), "--extension", extension, *profile["args"],
            # Test-only in-process model; no host usage or auth.
            "--offline", "--extension", str(provider), "--provider", "fixture", "--model", "fixed", "--"]

    def run(args):
        result = subprocess.run(args, env=env, cwd=project, capture_output=True,
                                text=True, check=True, timeout=15)
        assert (snapshot / "prompts/implement.md").read_text().strip() in result.stdout, result
        return [line for line in result.stderr.splitlines() if not line.startswith("Warning: No project session found")]

    assert run([*argv, "normal exit"]) == []
    # Pi gives explicit extensions separate module loaders. Observe the pinned
    # entry point's effective settings from the same loader in a disposable run.
    lines = run([str(probe) if arg == extension else arg for arg in argv] + ["inspect settings"])
    assert len(lines) == 1 and lines[0].startswith("rate-wait-policy "), lines
    [policy] = lines
    assert json.loads(policy.removeprefix("rate-wait-policy ")) == {
        "loaded": True, "waiting": True, "fallback": [], "preferSame": False,
        "settings": {"config": {"fallback-models": [], "prefer-the-same-model": False},
                     "loadedPaths": [], "warnings": []},
        "env": {"PI_LIMITS_WAIT_DEFAULT_WAITING": "true"},
    }, policy

    with subprocess.Popen(["timeout", "--kill-after=20s", "60m", *argv, "fixture lifecycle hold"],
                          env=env, cwd=project, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          start_new_session=True, bufsize=0) as proc:
        try:
            # The provider emits this when the synthetic turn is running.
            ready, _, _ = select.select([proc.stderr], [], [], 15)
            assert ready and proc.stderr.readline() == b"fixture reached provider\n"
            os.killpg(proc.pid, signal.SIGTERM)
            stdout, stderr = proc.communicate(timeout=10)
            assert proc.returncode in (128 + signal.SIGTERM, -signal.SIGTERM) and not stdout, (stdout, stderr)
        finally:
            if proc.returncode is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.communicate(timeout=10)
