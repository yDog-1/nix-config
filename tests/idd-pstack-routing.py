"""Run the shipped hook in Pi print mode with an in-process synthetic provider."""

import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile


pi, hook, provider = map(lambda path: str(Path(path).resolve()), sys.argv[1:])
marker = "Managed pstack routing (inline only):"
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    project = root / "project"
    project.mkdir()
    home = root / "home"
    env = {"HOME": str(home), "PATH": os.environ["PATH"], **{
        f"XDG_{name.upper()}_HOME": str(root / name) for name in ("cache", "config", "data", "state")
    }}
    assert subprocess.check_output([pi, "--version"], env=env, cwd=project, text=True).strip() == "1.11.0"
    role = root / "role.md"
    role.write_text("Fixture implementation role: do not widen scope.\n")
    poisoned = 'export default function () { throw new Error("unexpected discovery"); }\n'
    fixture_files = {}
    for base in (project / ".pi", home / ".pi/agent"):
        ext = base / "extensions/poison.mjs"
        ext.parent.mkdir(parents=True)
        ext.write_text(poisoned)
        sheet = base.parent / ".claude/pstack-models.md"
        sheet.parent.mkdir(parents=True, exist_ok=True)
        sheet.write_text("UNTRUSTED-PSTACK-OVERRIDE\n")
        fixture_files.update({ext: poisoned, sheet: "UNTRUSTED-PSTACK-OVERRIDE\n"})

    # Matched contract task and canned proposal. The same text, role, provider
    # and two-file rubric are used on both sides; nothing generates a patch.
    task = "Accept only positive integer limits in validator.py and preserve the caller's default in caller.py."
    proposal = {
        "validator.py": "def validate(value):\n    if type(value) is not int or value < 1:\n        raise ValueError('limit must be a positive integer')\n    return value\n",
        "caller.py": "from validator import validate\ndef limit(config):\n    return validate(config.get('limit', 3))\n",
    }
    base = [pi, "-p", "--offline", "--no-session", "--no-approve", "--no-extensions", "--no-mcp",
            "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files",
            "--append-system-prompt", str(role), "--extension", provider, "--provider", "fixture", "--model", "fixed"]

    def argv(extension=None):
        return [*base, *(["--extension", extension] if extension else []), "--", task]

    def score_proposal(work):
        for name, content in proposal.items():
            (work / name).write_text(content)
        script = """from caller import limit
assert limit({}) == 3
assert limit({'limit': 5}) == 5
try:
    limit({'limit': '5'})
except ValueError as exc:
    assert str(exc) == 'limit must be a positive integer'
else:
    raise AssertionError('invalid input accepted')
"""
        subprocess.run([sys.executable, "-B", "-c", script], cwd=work, env=env, timeout=10, check=True)

    prompts = []
    for label, extension in (("disabled", None), ("selected", hook)):
        result = subprocess.run(argv(extension), cwd=project, env=env, capture_output=True, text=True,
                                timeout=15, check=True)
        assert not result.stderr, result.stderr
        assert role.read_text().strip() in result.stdout
        assert "UNTRUSTED-PSTACK-OVERRIDE" not in result.stdout
        prompts.append(result.stdout)
        work = root / label
        work.mkdir()
        score_proposal(work)
    disabled, selected = prompts
    assert marker not in disabled and selected.count(marker) == 1
    assert selected.partition(marker)[0].rstrip() == disabled.rstrip()
    assert "trace the caller and callee" in selected

    broken = root / "broken.mjs"
    broken.write_text(poisoned)
    for extension in (broken, broken.with_name("missing.mjs")):
        result = subprocess.run(argv(str(extension)), cwd=project, env=env, capture_output=True,
                                text=True, timeout=15)
        assert result.returncode != 0 and "Failed to load extension" in result.stderr, result
        assert not result.stdout, result.stdout  # no provider turn was rendered

    for sig in (signal.SIGTERM, signal.SIGKILL):
        with subprocess.Popen([*argv(hook)[:-1], "fixture lifecycle hold"], cwd=project, env=env,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as proc:
            try:
                ready, _, _ = select.select([proc.stderr], [], [], 15)
                assert ready, "synthetic provider did not start"
                line = proc.stderr.readline()
                assert line == b"fixture reached provider\n", line
                proc_dir = Path(f"/proc/{proc.pid}")
                children = list(proc_dir.glob("task/*/children"))
                assert children and all(not entry.read_text().strip() for entry in children)
                os.killpg(proc.pid, sig)
                proc.communicate(timeout=10)
                expected = 128 + sig if sig == signal.SIGTERM else -sig
                assert proc.returncode == expected, proc.returncode
                assert not proc_dir.exists()
            finally:
                if proc.returncode is None:
                    os.killpg(proc.pid, signal.SIGKILL)
                    proc.communicate(timeout=10)
    assert all(path.read_text() == text for path, text in fixture_files.items())
    assert {p for p in project.rglob("*") if p.is_file()} == {p for p in fixture_files if project in p.parents}
    print("Matched canned patch: both profiles pass default, valid and invalid-input/diagnostic checks; only selected profile adds routing guidance.")
