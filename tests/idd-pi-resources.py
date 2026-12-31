"""Probe Pi CLI resource selection offline. Never send an RPC prompt."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    home = root / "home"
    agent = home / ".pi/agent"
    project = root / "project"
    selected = root / "selected"
    server_started = root / "mcp-started"

    def write(path, text):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return str(path)

    def extension(path, label):
        return write(path, 'export default function (pi) { pi.registerCommand('
                     + json.dumps(label) + ', {description: "fixture", handler: async () => {}}); }\n')

    def skill(path, label):
        return write(path, f"---\nname: {label}\ndescription: CLI fixture\n---\nSynthetic instruction.\n")

    user_resources = agent
    project_resources = project / ".pi"
    for base, label in ((user_resources, "fixture-user"), (project_resources, "fixture-project")):
        extension(base / "extensions" / f"{label}.ts", label)
        skill(base / "skills" / label / "SKILL.md", label)
        write(base / "mcp.json", json.dumps({"mcpServers": {label: {
            "command": sys.executable,
            "args": ["-c", f"from pathlib import Path; Path({str(server_started)!r}).touch()"],
        }}}))

    selected_ext = extension(selected / "extension.ts", "fixture-selected")
    selected_skill = skill(selected / "fixture-selected/SKILL.md", "fixture-selected")
    # HOME, cwd and every XDG root are disposable; no inherited provider or Pi environment.
    env = {"HOME": str(home), "PATH": os.environ["PATH"], **{
        f"XDG_{name.upper()}_HOME": str(root / name) for name in ("cache", "config", "data", "state")
    }}
    base_argv = [sys.argv[1], "--offline", "--no-session", "--no-mcp", "--mode", "rpc"]
    disabled = ["--no-approve", "--no-extensions", "--no-skills", "--no-prompt-templates",
                "--no-themes", "--no-context-files"]

    def commands(*options):
        proc = subprocess.run([*base_argv, *options], cwd=project, env=env,
                              input='{"id":"probe","type":"get_commands"}\n',
                              capture_output=True, text=True, timeout=15, check=True)
        [response] = [row for row in map(json.loads, proc.stdout.splitlines()) if row.get("id") == "probe"]
        assert response["success"], response
        return {(entry["source"], entry["name"]) for entry in response["data"]["commands"]}

    # Positive control: the user and project fixtures are actually discoverable.
    assert {("extension", "fixture-user"), ("skill", "skill:fixture-user"),
            ("extension", "fixture-project"), ("skill", "skill:fixture-project")} <= commands("--approve")
    assert commands(*disabled) == set()
    assert commands(*disabled, "--extension", selected_ext, "--skill", selected_skill) == {
        ("extension", "fixture-selected"), ("skill", "skill:fixture-selected"),
    }
    assert not server_started.exists(), "--no-mcp did not prevent fixture server execution"
