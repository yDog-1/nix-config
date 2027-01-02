"""Packaged generation handover, with synthetic GitHub, Pi, herdr and roots."""
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import importlib.util
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
from threading import Event, Thread

spec = importlib.util.spec_from_file_location("fixture", Path(__file__).with_name("issue-dev-autopilot.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


def mock(tool, args):
    root = Path(os.environ["MOCK_ROOT"])
    if tool == "nix-store":
        assert args[:3] == ["--store", "daemon", "--realise"] and args[4] == "--add-root" and args[6:] == ["--indirect"], args
        Path(args[5]).symlink_to(args[3])
        if os.environ.get("FAIL_PIN"):
            sys.exit("fixture pin failure after creating the root link")
        if os.environ.get("DELAY_PIN"):
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(15)
                client.connect(str(root / "pin-gate"))
                assert client.recv(1) == b"G"
    elif tool == "git":
        if os.environ.get("DELAY_REVIEW_CHECKOUT") and "--detach" in args and "worktree" in args and "add" in args:
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(15)
                client.connect(str(root / "checkout-gate"))
                assert client.recv(1) == b"G"
        fixture.mock(tool, args)
    elif tool == "rate-pi":
        fixture.log("rate-pi", {"argv": args, "cwd": os.getcwd(),
                               "waiting": os.environ.get("PI_LIMITS_WAIT_DEFAULT_WAITING"),
                               "only_waiting": {key for key in os.environ if key.startswith("PI_LIMITS_WAIT_")}
                               == {"PI_LIMITS_WAIT_DEFAULT_WAITING"},
                               "gh_token_absent": "GH_TOKEN" not in os.environ,
                               "agent_dir": os.environ.get("PI_CODING_AGENT_DIR")})
        if os.environ.get("HOLD_RATE_PI"):
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(15)
                client.connect(str(root / "rate-gate"))
                # Do not time out independently and mask a failed worker cancellation.
                client.settimeout(None)
                client.recv(1)
        else:
            fixture.mock("pi", args)
    elif tool == "pi":
        prompt = Path(args[args.index("--append-system-prompt") + 1])
        fixture.log("prompt-snapshots", prompt.read_text().strip())
        fixture.log("pi-argv", args)
        fixture.log("pi-launch", {"executable": os.environ.get("IDD_FIXTURE_PI_EXECUTABLE"),
                                  "agent_dir": os.environ.get("PI_CODING_AGENT_DIR")})
        try:
            fixture.mock(tool, args)
        finally:
            if os.environ.get("DELAY_FINALIZATION"):
                (root / "pi-exited").touch()
    else:
        fixture.log("gh-argv", args)
        account = root / "account"
        if args == ["api", "user", "--jq", ".login"] and account.exists():
            login = account.read_text().strip()
            if not login:
                sys.exit(1)
            print(login)
            return
        failed_snapshot, _, ordinal = os.environ.get("FAIL_WORKER_SNAPSHOT", "").partition(":")
        if failed_snapshot and any(arg.endswith("/" + failed_snapshot) for arg in args):
            counter = root / "snapshot-count"
            count = int(counter.read_text()) + 1 if counter.exists() else 1
            counter.write_text(str(count))
            if count == int(ordinal or "1"):
                fixture.log("failed-snapshots", failed_snapshot)
                sys.exit(1)
        query = os.environ.get("DELAY_FINALIZATION_QUERY", "issue.graphql")
        if (os.environ.get("DELAY_FINALIZATION") and (root / "pi-exited").exists()
                and any(arg.endswith("/" + query) for arg in args)):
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


def install_mocks(root):
    for tool in ("pi", "rate-pi", "gh", "git", "nix-store"):
        exe = root / "bin" / tool
        exe.write_text(f'#!{shutil.which("bash")}\nexec {shlex.join([sys.executable, __file__, tool])} "$@"\n')
        exe.chmod(0o700)


def test_enrolled_legacy(root, old, new, poll):
    os.environ["ISSUE_DEV_BIN"] = old
    legacy, _, _ = fixture.setup(root)
    state = legacy.with_name("issue-dev-managed")
    install_mocks(root)
    env = os.environ | {"QUEUE_ONLY": "1"}
    env.pop("ISSUE_DEV_LEGACY_STATE", None)

    def run(exe, *args, status=0):
        result = subprocess.run([exe, *args], capture_output=True, text=True, timeout=20, env=env)
        assert result.returncode == status, (args, result)
        return result

    def snapshot(directory):
        return {p.relative_to(directory): os.readlink(p) if p.is_symlink() else p.read_bytes() if p.is_file() else None
                for p in directory.rglob("*")}

    def blocked(*args):
        result = run(new, *args, status=1)
        assert f"legacy generation exists at {legacy / 'generation'}" in result.stderr, result
        assert not result.stdout, result

    enabled = legacy / "enabled"
    enabled.unlink()
    run(old, "enroll-generation")
    enabled.touch()
    fixture.write(fixture.model_file(fixture.REPO), dict(
        issues={"1": fixture.issue(fixture.REPO, 1, labels=["agent:ready"])}, prs=[]))
    run(old, "schedule-initial", fixture.REPO)
    assert "pending=1 running=0 settled=0" in run(old, "generation-status").stdout
    [queued] = (root / "queued").read_text().splitlines()
    old_before = snapshot(legacy)
    effects = {name: (root / name).read_bytes() for name in ("gh-argv", "queued")}

    blocked("enroll-generation")
    assert not state.exists(), state
    state.mkdir()
    (state / "enabled").touch()
    new_before = snapshot(state)
    blocked("generation-status")
    blocked("_poll", poll)
    blocked("schedule-initial", fixture.REPO)
    blocked(*json.loads(queued)[1:])
    export = root / "offline-copy"
    export.mkdir(mode=0o700)
    assert "journal missing" in run(new, "inspect-legacy-copy", export, fixture.REPO, "1").stdout
    assert snapshot(legacy) == old_before
    assert snapshot(state) == new_before
    assert all((root / name).read_bytes() == value for name, value in effects.items())
    assert not (root / "starts").exists() and not (root / "writes").exists()


def test(root, a, b, poll, invalid, skill_launcher, web_launcher):
    os.environ["ISSUE_DEV_BIN"] = a
    legacy, _, git = fixture.setup(root)
    state = legacy.with_name("issue-dev-managed")
    (legacy / "merge-enabled").touch()
    clone = root / "ghq/github.com" / fixture.REPO
    tree = legacy / "worktrees" / fixture.REPO / "issue-104"
    git("-C", clone, "worktree", "add", "-b", "issue-dev/issue-104", tree)
    (tree / "local.txt").write_bytes(b"uncommitted legacy work\n")
    record = legacy / "jobs" / fixture.REPO / "issue-104" / (hashlib.sha256(b"initial").hexdigest() + ".event")
    record.parent.mkdir(parents=True)
    record.write_bytes(b"1 started\n")

    def legacy_snapshot():
        return {p.relative_to(legacy): p.read_bytes() if p.is_file() else None for p in legacy.rglob("*")}

    before = legacy_snapshot()
    install_mocks(root)
    # Legacy mutable XDG links can disappear or be repointed during activation.
    live = root / "config-home/issue-dev"
    for repo in (fixture.REPO, fixture.OTHER):
        fixture.write(fixture.model_file(repo), dict(issues={str(n): fixture.issue(repo, n, labels=["agent:ready"]) for n in (1, 2)}, prs=[]))
    enabled = state / "enabled"
    gen = state / "generation"

    def run(exe, *args, status=0, **env):
        result = subprocess.run([exe, *args], capture_output=True, text=True, timeout=20,
                                env=os.environ | {"QUEUE_ONLY": "1"} | env)
        assert result.returncode == status, (args, result)
        return result

    def logs(name):
        path = root / name
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def journal(repo, n):
        return state / "jobs" / repo / f"issue-{n}" / (hashlib.sha256(b"initial").hexdigest() + ".event")

    run(a, "_poll", poll)
    assert not state.exists(), state
    run(a, "enroll-generation")
    run(a, "_poll", poll)
    run(a, "schedule-initial", fixture.REPO)
    for mode in ("_poll", "schedule-initial"):
        target = poll if mode == "_poll" else fixture.REPO
        assert "unsupported profile argument" in run(invalid, mode, target, status=1).stderr
    assert set(state.iterdir()) == {gen}
    assert "pending=0 running=0 settled=0" in run(a, "generation-status").stdout
    for effect in ("gh-argv", "queued", "starts", "writes"):
        assert not logs(effect), effect
    assert legacy_snapshot() == before
    worktrees = subprocess.check_output(["git", "-C", clone, "worktree", "list", "--porcelain"], text=True)
    assert f"worktree {tree}" in worktrees.splitlines(), worktrees
    enabled.touch()
    assert "unsupported profile argument" in run(invalid, "schedule-initial", fixture.REPO, status=1).stderr
    # A store-backed web extension, executable and config in the same
    # snapshot do not grant a managed web capability.
    for launcher, field in ((skill_launcher, "skills"), (web_launcher, "extensions")):
        for args in (("_poll", poll), ("schedule-initial", fixture.REPO)):
            err = run(launcher, *args, status=1).stderr
            assert f"implementation profile: {field}: no managed Pi bundles are approved" in err, err
            assert f"set {field} = [] in managed-config.nix and rebuild" in err, err
    for effect in ("gh-argv", "queued", "starts", "writes", "pi-launch"):
        assert not logs(effect), effect
    assert not list(gen.glob("root-*"))
    assert str(Path(a).parent.parent) in run(a, "generation-status").stdout
    # Stop automation while the mock nix-store command is still registering
    # the root. The intent must settle without even calling synthetic herdr.
    with socket.socket(socket.AF_UNIX) as gate:
        gate.settimeout(15)
        gate.bind(str(root / "pin-gate"))
        gate.listen()
        with subprocess.Popen([a, "schedule-initial", fixture.REPO], text=True, stdout=subprocess.PIPE,
                              stderr=subprocess.PIPE, env=os.environ | {"DELAY_PIN": "1", "QUEUE_ONLY": "1"}) as dispatch:
            with gate.accept()[0] as pinning:
                [cancelled_root] = gen.glob("root-*")
                assert "pending=1" in run(a, "generation-status").stdout
                enabled.unlink()
                pinning.sendall(b"G")
            out, err = dispatch.communicate(timeout=20)
            assert dispatch.returncode == 0, (out, err)
    assert not logs("queued") and not logs("starts") and not journal(fixture.REPO, 1).exists()
    assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
    enabled.touch()
    error = run(a, "schedule-initial", fixture.REPO, status=1, FAIL_PIN="1").stderr
    assert "generation GC root not confirmed; no worker submitted" in error, error
    assert not logs("queued") and not logs("starts") and not journal(fixture.REPO, 1).exists()
    status = run(a, "generation-status").stdout
    assert "pending=0 running=0 settled=1" in status, status
    [failed_root] = gen.glob("root-*")
    assert failed_root.is_symlink() and not cancelled_root.is_symlink()
    # DEBUG fires on the first command in A's already-open script. Repoint
    # the synthetic profile before the script sets its launcher identity.
    profile, replacement, startup = (root / name for name in ("profile", "replacement", "startup.sh"))
    profile.symlink_to(a)
    replacement.symlink_to(b)
    startup.write_text('trap \'trap - DEBUG; unset BASH_ENV; mv -T -- "$REPLACEMENT" "$PROFILE"\' DEBUG\n')
    run(profile, "schedule-initial", fixture.REPO, BASH_ENV=str(startup), PROFILE=str(profile), REPLACEMENT=str(replacement))
    assert os.readlink(profile) == b
    [first_argv] = logs("queued")
    assert first_argv[:2] == [a, "_worker"], first_argv
    [first_root] = gen.glob("root-*")
    assert os.readlink(first_root) == str(Path(a).parent.parent) and not failed_root.is_symlink()

    run(*first_argv, status=1, FAIL_WORKER_SNAPSHOT="issue.graphql")
    assert logs("failed-snapshots") == ["issue.graphql"] and not logs("starts")
    assert not journal(fixture.REPO, 1).exists()
    assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
    run(a, "schedule-initial", fixture.REPO)
    _, fetch_argv = logs("queued")
    assert fetch_argv[2] != first_argv[2] and fetch_argv[3:] == first_argv[3:]
    assert not first_root.is_symlink()
    [fetch_root] = gen.glob("root-*")
    run(*fetch_argv, status=1, FAIL_FETCH="1")
    attempt = journal(fixture.REPO, 1).read_bytes()
    assert attempt.split()[:3] == [b"1", b"started", b"exited"], attempt
    assert not logs("starts") and not logs("prompt-snapshots")
    assert fetch_root.is_symlink() and "settled=1" in run(a, "generation-status").stdout
    run(b, "reconcile-issues", fixture.OTHER)
    assert str(Path(b).parent.parent) in run(b, "generation-status").stdout
    assert not fetch_root.is_symlink() and journal(fixture.REPO, 1).read_bytes() == attempt
    assert logs("queued") == [first_argv, fetch_argv]

    for ordinal in (2, 3, 4):
        run(a, "schedule-initial", fixture.REPO)
        late_argv = logs("queued")[-1]
        (root / "snapshot-count").unlink(missing_ok=True)
        run(*late_argv, status=1, FAIL_WORKER_SNAPSHOT=f"issue.graphql:{ordinal}")
        assert logs("failed-snapshots") == ["issue.graphql"] * ordinal
        assert not logs("starts") and journal(fixture.REPO, 1).read_bytes() == attempt
        status = run(a, "generation-status").stdout
        assert "pending=0 running=0 settled=1" in status, (ordinal, status)
    run(a, "schedule-initial", fixture.REPO)
    queued = logs("queued")
    assert len(queued) == 6
    argv = queued[-1]
    assert argv[:2] == [a, "_worker"] and argv != first_argv, argv
    [a_root] = gen.glob("root-*")
    assert os.readlink(a_root) == str(Path(a).parent.parent)
    assert "awaiting herdr handoff" in run(b, "_poll", poll, status=1).stderr
    (live / "repos").unlink()
    (live / "implement.md").write_text("mutable activation config: never use")
    (live / "managed.json").write_text("mutable activation config: never use")
    ambient_agent = root / "ambient-agent"
    ambient_agent.mkdir()
    web_snapshot = (Path(web_launcher).parent.parent / "config").readlink()
    shutil.copyfile(web_snapshot / "web-search.json", ambient_agent / "web-search.json")
    with socket.socket(socket.AF_UNIX) as gate:
        gate.settimeout(15)
        gate.bind(str(root / "gate"))
        gate.listen()
        with subprocess.Popen(argv, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              env=os.environ | {"DELAY_FINALIZATION": "1",
                                                "PI_CODING_AGENT_DIR": str(ambient_agent)}) as worker:
            with gate.accept()[0] as waiting:
                assert "generation busy" in run(b, "_poll", poll).stderr
                assert a_root.is_symlink() and logs("queued") == queued
                assert logs("prompt-snapshots") == ["immutable A"]
                assert journal(fixture.REPO, 1).read_text().split()[:2] == ["2", "started"]
                assert not journal(fixture.OTHER, 1).exists()
                waiting.sendall(b"G")
            out, err = worker.communicate(timeout=20)
            assert worker.returncode == 0, (out, err)
    final = journal(fixture.REPO, 1).read_bytes()
    assert final.split()[:2] == [b"2", b"done"], final
    run(b, "_poll", poll)
    next_argv = logs("queued")[-1]
    assert next_argv[:2] == [b, "_worker"] and fixture.OTHER in next_argv, next_argv
    assert not a_root.is_symlink()
    [b_root] = list(gen.glob("root-*"))
    assert os.readlink(b_root) == str(Path(b).parent.parent)
    run(*next_argv)
    assert logs("prompt-snapshots") == ["immutable A", "immutable B"]
    old_args, new_args = logs("pi-argv")
    # Ambient settings remain available to ordinary Pi; they do not cause
    # IDD to select a web adapter or pass a web configuration to the worker.
    snapshot = (Path(a).parent.parent / "config").readlink()
    profile = json.loads((snapshot / "managed.json").read_text())["profiles"]["implementation"]
    assert logs("pi-launch")[0] == {"executable": profile["executable"], "agent_dir": str(ambient_agent)}
    assert old_args[14:16] == ["--append-system-prompt", str(snapshot / "prompts/implement.md")], old_args
    isolation = ["-p", "--no-approve", "--no-extensions", "--no-mcp", "--no-skills",
                 "--no-prompt-templates", "--no-themes", "--no-context-files"]
    configured = ["--model", "model with spaces; $(false)", "--thinking", "high"]
    for args, options in ((old_args, []), (new_args, configured)):
        assert args[:8] == isolation and args[-2] == "--", args
        assert args[16:-2] == options and args[-1].startswith("Work on yDog-1/"), args
    assert logs("queued") == [*queued, next_argv]
    assert journal(fixture.REPO, 1).read_bytes() == final
    assert journal(fixture.OTHER, 1).read_text().split()[:2] == ["1", "done"]


def test_rate_worker(root, launcher, cancelled):
    os.environ["ISSUE_DEV_BIN"] = launcher
    legacy, _, _ = fixture.setup(root)
    install_mocks(root)
    state = legacy.with_name("issue-dev-managed")
    repo = fixture.REPO
    fixture.write(fixture.model_file(repo), dict(issues={"1": fixture.issue(repo, 1, labels=["agent:ready"])}, prs=[]))
    agent = str(root / "ambient-agent")
    env = os.environ | {"QUEUE_ONLY": "1", "ISSUE_DEV_TIMEOUT": "60s", "PI_CODING_AGENT_DIR": agent,
                        "PI_LIMITS_WAIT_DEFAULT_WAITING": "false", "PI_LIMITS_WAIT_DISABLE_ALL_WAITING": "true",
                        "PI_LIMITS_WAIT_CONTROL_FILE": str(root / "skip"), "GH_TOKEN": "synthetic-only"}

    def run(args, status=0):
        result = subprocess.run(args, env=env, capture_output=True, text=True, timeout=25)
        assert result.returncode == status, (args, result)
        return result

    run([launcher, "enroll-generation"])
    (state / "enabled").touch()
    run([launcher, "schedule-initial", repo])
    [queued] = (root / "queued").read_text().splitlines()
    worker_argv = json.loads(queued)
    assert worker_argv[:2] == [launcher, "_worker"], worker_argv
    assert not (root / "rate-pi").exists()
    if cancelled:
        with socket.socket(socket.AF_UNIX) as gate:
            gate.settimeout(15)
            gate.bind(str(root / "rate-gate"))
            gate.listen()
            with subprocess.Popen(worker_argv, env=env | {"HOLD_RATE_PI": "1"}, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, text=True) as worker:
                try:
                    with gate.accept()[0] as pi:
                        pi.settimeout(10)
                        # Signal IDD, not the child. Only IDD can terminate its Pi group.
                        worker.send_signal(signal.SIGTERM)
                        out, err = worker.communicate(timeout=15)
                        assert worker.returncode == 1 and "unresolved generation claim" in err, (out, err)
                        assert pi.recv(1) == b"", "Pi survived managed-worker cancellation"
                finally:
                    if worker.poll() is None:
                        worker.send_signal(signal.SIGTERM)
                        worker.communicate(timeout=15)
    else:
        run(worker_argv)

    snapshot = (Path(launcher).parent.parent / "config").readlink()
    extension = (snapshot / "rate-wait.ts").readlink()
    tree = state / "worktrees" / repo / "issue-1"
    base = subprocess.check_output(["git", "-C", str(root / "remote"), "rev-parse", "main"], env=env, text=True).strip()
    [call] = map(json.loads, (root / "rate-pi").read_text().splitlines())
    assert call == {"argv": ["-p", "--no-approve", "--no-extensions", "--no-mcp", "--no-skills",
                             "--no-prompt-templates", "--no-themes", "--no-context-files",
                             "--session-dir", str(state / "sessions" / repo / "issue-1"),
                             "--session-id", repo.replace("/", "-") + "-issue-1", "--name", f"{repo}/issue#1",
                             "--append-system-prompt", str(snapshot / "prompts/implement.md"),
                             "--extension", str(extension), "--", f"Work on {repo} Issue #1 on branch issue-dev/issue-1; "
                             f"default base is main at {base}. Implement the issue and open its linked PR."],
                    "cwd": str(tree), "waiting": "true", "only_waiting": True,
                    "gh_token_absent": True, "agent_dir": agent}, call
    job = state / "jobs" / repo / "issue-1"
    [record] = job.glob("*.event")
    status = run([launcher, "generation-status"]).stdout
    if cancelled:
        assert record.read_text().split()[:3] == ["1", "started", "-"], record.read_text()
        assert "pending=0 running=1 settled=0" in status, status
        assert (state / "generation" / f"root-{worker_argv[2]}").is_symlink()
    else:
        assert record.read_text().split()[:2] == ["1", "done"], record.read_text()
        assert (job / "initial-start").read_text().split()[1:] == ["1", "-"]
        assert "pending=0 running=0 settled=1" in status, status


def test_ghron_hook(root, path, a, b, poll, hook_poll, broken, failed_review=False):
    spec = importlib.util.spec_from_file_location("golden", Path(__file__).with_name("idd-golden.py"))
    golden = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(golden)
    case = golden.Case(root, a, path)
    install_mocks(root)
    case.seed_pr_branch()
    case.issues(fixture.issue(fixture.REPO, 1))
    pr = case.pr()
    case.edit(lambda data: data.update(prs=[pr]))
    fixture.write(fixture.model_file(fixture.OTHER), dict(
        issues={"1": fixture.issue(fixture.OTHER, 1, labels=["agent:ready"])}, prs=[]))
    case.state = case.state.with_name("issue-dev-managed")

    def run(*args, status=0, **env):
        proc = subprocess.run(args, capture_output=True, text=True, timeout=20,
                              env=os.environ | {"QUEUE_ONLY": "1"} | env)
        assert proc.returncode == status, (args, proc)
        return proc

    run(a, "enroll-generation")
    if failed_review:
        (case.state / "merge-enabled").touch()
    (case.state / "enabled").touch()
    gen = case.state / "generation"

    # Run the unmodified, pinned ghron binary. The CONNECT endpoint accepts
    # only the GitHub API authority and terminates TLS locally; it never
    # opens an upstream connection. Only the test CA and token are used.
    cert, key = root / "fixture.pem", root / "fixture.key"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=api.github.com", "-addext", "subjectAltName=DNS:api.github.com",
                    "-out", cert, "-keyout", key], check=True, capture_output=True, timeout=10)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    response = json.dumps({"data": {"repository": {"pullRequests": fixture.conn([pr])}}}).encode()

    class API(BaseHTTPRequestHandler):
        def do_POST(self):
            assert self.path == "/graphql" and self.headers["Authorization"] == "Bearer fixture-ghron-token"
            data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            assert "pullRequests" in data["query"]
            assert (data["variables"]["owner"], data["variables"]["name"]) == ("yDog-1", "widget")
            self.server.fetched.set()
            assert self.server.release.wait(15), "fixture did not release the GraphQL response"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(response)))
            self.end_headers()
            self.wfile.write(response)

    class Proxy(BaseHTTPRequestHandler):
        def do_CONNECT(self):
            assert self.path == "api.github.com:443"
            self.send_response(200)
            self.end_headers()
            self.connection.settimeout(18)
            with tls.wrap_socket(self.connection, server_side=True) as local_tls:
                API(local_tls, self.client_address, self.server)

    def ghron_cycle(login=None, concurrent=False):
        with HTTPServer(("127.0.0.1", 0), Proxy) as proxy:
            proxy.timeout = 20
            proxy.fetched, proxy.release = Event(), Event()
            thread = Thread(target=proxy.handle_request, daemon=True)
            thread.start()
            env = os.environ | {
                "HTTPS_PROXY": f"http://127.0.0.1:{proxy.server_port}", "NO_PROXY": "",
                "SSL_CERT_FILE": str(cert), "QUEUE_ONLY": "1", "TEST_SCHEDULE_AFTER": "1" if login is not None else "0",
            }
            with subprocess.Popen([a, "_poll", hook_poll], env=env, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, text=True) as proc:
                try:
                    assert proxy.fetched.wait(15), "ghron did not reach the isolated GraphQL endpoint"
                    if concurrent:
                        assert "generation busy" in run(a, "_poll", hook_poll).stderr
                        assert not case.logs("queued") and not list(gen.glob("root-*"))
                    if login is not None:
                        # Reconciliation has already passed its account check.
                        # Both the subsequent hook and scheduler must stop
                        # before any job/API effect uses the new credential.
                        before = len(case.logs("gh-argv"))
                        (root / "account").write_text(login)
                finally:
                    proxy.release.set()
                out, err = proc.communicate(timeout=20)
                assert proc.returncode == int(login is not None), (out, err)
            thread.join(timeout=2)
            assert not thread.is_alive()
        if login is not None:
            (root / "account").unlink()
            assert "detect-pr requires the yDog-1 GitHub CLI account" in err, err
            assert "schedule-initial requires the yDog-1 GitHub CLI account" in err, err
            assert case.logs("gh-argv")[before:] == [["api", "user", "--jq", ".login"]] * 2
            assert not case.logs("queued") and not case.logs("writes") and not list(gen.glob("root-*"))

    ghron_cycle(login="other-user")
    ghron_cycle(login="")  # gh API account lookup failed
    ghron_cycle(concurrent=True)
    [first_argv] = case.logs("queued")
    assert first_argv[:2] == [a, "_worker"] and first_argv[3:7] == ["run", "pr", fixture.REPO, "87"], first_argv
    [first_root] = gen.glob("root-*")
    assert os.readlink(first_root) == str(Path(a).parent.parent)
    assert "awaiting herdr handoff" in run(a, "_poll", hook_poll, status=1).stderr

    if failed_review:
        job = case.state / "jobs" / fixture.REPO / "pr-87"
        run(*first_argv, status=1, PI_EXIT="1",
            PI_RESULT=f"REVIEW-RESULT {case.head} NO-FINDINGS\nMERGE {case.head}")
        [record] = job.glob("*.event")
        first_attempt = record.read_bytes()
        assert len(case.logs("starts")) == 1
        assert not (job / "review-result.pending").exists()
        assert not list(job.glob("*.merge")) and not case.logs("merge-requests")
        assert not any("review-result:" in str(write) or "APPROVE" in str(write)
                       for write in case.logs("writes"))
        status = run(a, "generation-status").stdout
        assert "pending=0 running=0 settled=1" in status, status
        assert first_attempt.split()[:4] == [b"1", b"started", b"pi", case.head.encode()], first_attempt
        ghron_cycle()
        queued = case.logs("queued")
        assert len(queued) == 2
        retry = queued[-1]
        assert retry[2] != first_argv[2] and retry[3:] == first_argv[3:]
        assert record.read_bytes() == first_attempt
        run(*retry, PI_RESULT=f"REVIEW-RESULT {case.head} NO-FINDINGS")
        result = record.read_bytes()
        assert result.split()[:3] == [b"2", b"done", b"result"], result
        assert len(case.logs("starts")) == 2
        assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
        ghron_cycle()
        assert case.logs("queued") == queued and record.read_bytes() == result
        return

    run(*first_argv, status=1, FAIL_WORKER_SNAPSHOT="pr.graphql")
    job = case.state / "jobs" / fixture.REPO / "pr-87"
    assert case.logs("failed-snapshots") == ["pr.graphql"] and not case.logs("starts")
    assert not list(job.glob("*.event"))
    assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
    ghron_cycle()
    _, late_argv = case.logs("queued")
    assert late_argv[2] != first_argv[2] and late_argv[3:] == first_argv[3:]
    assert not first_root.is_symlink()
    (root / "snapshot-count").unlink()
    writes = case.logs("writes")
    run(*late_argv, status=1, FAIL_WORKER_SNAPSHOT="pr.graphql:2")
    assert case.logs("failed-snapshots") == ["pr.graphql"] * 2
    assert not case.logs("starts") and not list(job.glob("*.event"))
    assert case.logs("writes") == writes
    status = run(a, "generation-status").stdout
    assert "pending=0 running=0 settled=1" in status, status
    ghron_cycle()
    stopped_argv = case.logs("queued")[-1]
    enabled = case.state / "enabled"
    writes = case.logs("writes")
    with socket.socket(socket.AF_UNIX) as gate:
        gate.settimeout(15)
        gate.bind(str(root / "checkout-gate"))
        gate.listen()
        with subprocess.Popen(stopped_argv, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              env=os.environ | {"DELAY_REVIEW_CHECKOUT": "1"}) as worker:
            with gate.accept()[0] as checkout:
                [record] = job.glob("*.event")
                attempt = record.read_bytes()
                assert attempt.split()[:3] == [b"1", b"started", b"prepare"], attempt
                enabled.unlink()
                checkout.sendall(b"G")
            out, err = worker.communicate(timeout=20)
            assert worker.returncode == 0, (out, err)
    assert not case.logs("starts") and case.logs("writes") == writes
    assert record.read_bytes() == attempt
    assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
    enabled.touch()
    # Same prompts and repositories as A; changing just the configured Pi
    # executable creates a separate generation with its own immutable root.
    run(broken, "detect", "pr", fixture.REPO, "87", ISSUE_DEV_BIN=broken)
    failed_exec_argv = case.logs("queued")[-1]
    assert failed_exec_argv[:2] == [broken, "_worker"], failed_exec_argv
    assert str(Path(broken).parent.parent) in run(a, "generation-status").stdout
    result = run(*failed_exec_argv, status=127)
    assert "could not start Pi" in result.stdout + result.stderr, result
    assert not case.logs("starts") and case.logs("writes") == writes
    assert record.read_bytes().split()[:3] == [b"2", b"started", b"prepare"]
    assert "pending=0 running=0 settled=1" in run(a, "generation-status").stdout
    ghron_cycle()
    queued = case.logs("queued")
    assert len(queued) == 5
    argv = queued[-1]
    [root_link] = gen.glob("root-*")

    with socket.socket(socket.AF_UNIX) as gate:
        gate.settimeout(15)
        gate.bind(str(root / "gate"))
        gate.listen()
        env = os.environ | {"DELAY_FINALIZATION": "1", "DELAY_FINALIZATION_QUERY": "pr.graphql",
                            "PI_RESULT": f"REVIEW-RESULT {case.head} NO-FINDINGS"}
        with subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as worker:
            with gate.accept()[0] as waiting:
                assert "generation busy" in run(b, "_poll", poll).stderr
                assert root_link.is_symlink() and case.logs("queued") == queued
                assert case.logs("prompt-snapshots") == ["immutable A"]
                waiting.sendall(b"G")
            out, err = worker.communicate(timeout=20)
            assert worker.returncode == 0, (out, err)
    [record] = job.glob("*.event")
    result = record.read_bytes()
    assert result.split()[:3] == [b"3", b"done", b"result"], result
    ghron_cycle()
    assert record.read_bytes() == result and case.logs("queued") == queued
    assert not root_link.is_symlink() and len(case.logs("starts")) == 1
    for boundary in ("unexpected-gh", "unexpected-git", "unexpected-pi"):
        assert not case.logs(boundary), (boundary, case.logs(boundary))


if __name__ == "__main__":
    if sys.argv[1] in {"gh", "git", "pi", "rate-pi", "nix-store"}:
        mock(sys.argv[1], sys.argv[2:])
    else:
        a, b, poll, hook_poll, old, invalid, broken, skill_launcher, web_launcher, rate_launcher = sys.argv[1:]
        path = os.environ["PATH"]
        with tempfile.TemporaryDirectory(prefix="idd-enrolled-", dir="/tmp") as directory:
            test_enrolled_legacy(Path(directory), old, a, poll)
        os.environ["PATH"] = path
        with tempfile.TemporaryDirectory(prefix="idd-gen-", dir="/tmp") as directory:
            test(Path(directory), a, b, poll, invalid, skill_launcher, web_launcher)
        for cancelled in (False, True):
            os.environ["PATH"] = path
            with tempfile.TemporaryDirectory(prefix="idd-rate-", dir="/tmp") as directory:
                test_rate_worker(Path(directory), rate_launcher, cancelled)
        with tempfile.TemporaryDirectory(prefix="idd-failed-review-", dir="/tmp") as directory:
            test_ghron_hook(Path(directory), path, a, b, poll, hook_poll, broken, failed_review=True)
        with tempfile.TemporaryDirectory(prefix="idd-ghron-", dir="/tmp") as directory:
            test_ghron_hook(Path(directory), path, a, b, poll, hook_poll, broken)
