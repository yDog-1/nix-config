"""Packaged generation handover, with synthetic GitHub, Pi, herdr and roots."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile

spec = importlib.util.spec_from_file_location("fixture", Path(__file__).with_name("issue-dev-autopilot.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


def mock(tool, args):
    root = Path(os.environ["MOCK_ROOT"])
    if tool == "nix-store":
        assert args[:3] == ["--store", "daemon", "--realise"] and args[4] == "--add-root" and args[6:] == ["--indirect"], args
        Path(args[5]).symlink_to(args[3])
    elif tool == "pi":
        prompt = Path(args[args.index("--append-system-prompt") + 1])
        fixture.log("prompt-snapshots", prompt.read_text().strip())
        fixture.mock(tool, args)
        if os.environ.get("DELAY_FINALIZATION"):
            (root / "pi-exited").touch()
    else:
        if (os.environ.get("DELAY_FINALIZATION") and (root / "pi-exited").exists()
                and any(arg.endswith("/issue.graphql") for arg in args)):
            try:
                (root / "delayed-read").mkdir()
            except FileExistsError:
                pass
            else:
                with socket.socket(socket.AF_UNIX) as client:
                    client.settimeout(15)
                    client.connect(str(root / "gate"))
                    assert client.recv(1) == b"G"
        fixture.mock(tool, args)


def test(root, a, b, poll):
    os.environ["ISSUE_DEV_BIN"] = a
    state, _, _ = fixture.setup(root)
    for tool in ("pi", "gh", "nix-store"):
        exe = root / "bin" / tool
        exe.write_text(f'#!{shutil.which("bash")}\nexec {shlex.join([sys.executable, __file__, tool])} "$@"\n')
        exe.chmod(0o700)
    # Legacy mutable XDG links can disappear or be repointed during activation.
    live = root / "config-home/issue-dev"
    for repo in (fixture.REPO, fixture.OTHER):
        fixture.write(fixture.model_file(repo), dict(issues={str(n): fixture.issue(repo, n, labels=["agent:ready"]) for n in (1, 2)}, prs=[]))
    enabled = state / "enabled"
    enabled.unlink()
    gen = state / "generation"

    def run(exe, *args, status=0):
        result = subprocess.run([exe, *args], capture_output=True, text=True, timeout=20, env=os.environ | {"QUEUE_ONLY": "1"})
        assert result.returncode == status, (args, result)
        return result

    def logs(name):
        path = root / name
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def journal(repo, n):
        return state / "jobs" / repo / f"issue-{n}" / (hashlib.sha256(b"initial").hexdigest() + ".event")

    run(a, "enroll-generation")
    run(a, "schedule-initial", fixture.REPO)
    assert not logs("queued") and not (gen / "dispatch.lock").exists()
    assert "pending=0 running=0 settled=0" in run(a, "generation-status").stdout
    enabled.touch()
    run(a, "schedule-initial", fixture.REPO)
    [argv] = logs("queued")
    assert argv[:2] == [a, "_worker"], argv
    [a_root] = list(gen.glob("root-*"))
    assert os.readlink(a_root) == str(Path(a).parent.parent)
    assert "awaiting herdr handoff" in run(b, "_poll", poll, status=1).stderr
    (live / "repos").unlink()
    (live / "implement.md").write_text("mutable activation config: never use")
    with socket.socket(socket.AF_UNIX) as gate:
        gate.settimeout(15)
        gate.bind(str(root / "gate"))
        gate.listen()
        with subprocess.Popen(argv, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              env=os.environ | {"DELAY_FINALIZATION": "1"}) as worker:
            with gate.accept()[0] as waiting:
                assert "generation busy" in run(b, "_poll", poll).stderr
                assert a_root.is_symlink() and len(logs("queued")) == 1
                assert logs("prompt-snapshots") == ["immutable A"]
                assert journal(fixture.REPO, 1).read_text().split()[1] == "started"
                assert not journal(fixture.OTHER, 1).exists()
                waiting.sendall(b"G")
            out, err = worker.communicate(timeout=20)
            assert worker.returncode == 0, (out, err)
    final = journal(fixture.REPO, 1).read_bytes()
    assert final.split()[:2] == [b"1", b"done"], final
    run(b, "_poll", poll)
    _, next_argv = logs("queued")
    assert next_argv[:2] == [b, "_worker"] and fixture.OTHER in next_argv, next_argv
    assert not a_root.is_symlink()
    [b_root] = list(gen.glob("root-*"))
    assert os.readlink(b_root) == str(Path(b).parent.parent)
    run(*next_argv)
    assert logs("prompt-snapshots") == ["immutable A", "immutable B"]
    assert len(logs("queued")) == 2
    assert journal(fixture.REPO, 1).read_bytes() == final
    assert journal(fixture.OTHER, 1).read_text().split()[:2] == ["1", "done"]


if __name__ == "__main__":
    if sys.argv[1] in {"gh", "pi", "nix-store"}:
        mock(sys.argv[1], sys.argv[2:])
    else:
        with tempfile.TemporaryDirectory(prefix="idd-gen-", dir="/tmp") as directory:
            test(Path(directory), *sys.argv[1:])
