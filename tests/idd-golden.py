"""Black-box transcripts of the packaged issue-dev CLI and its boundaries."""
import argparse
from contextlib import contextmanager
import difflib
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile


spec = importlib.util.spec_from_file_location("fixture", Path(__file__).with_name("issue-dev-autopilot.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)
REPO, OWNER = fixture.REPO, fixture.OWNER
conn, issue, label = fixture.conn, fixture.issue, fixture.label
INITIAL_EVENT = hashlib.sha256(b"initial").hexdigest() + ".event"
INITIAL_DIAGNOSTIC = re.compile(
    r"\n\n- Piの終了状況: `(?:unobserved|not-started|exited-zero|exited-nonzero|externally-terminated)`"
    r"\n- 観測した工程: `(?:unobserved|fetch|prepare|launch|pi-exec)`"
    r"\n- 検証済みチェックポイント: `(?:none-verified|worktree-prepared)`"
    r"\n- 対応PRの照合結果: `(?:unverifiable|not-found|confirmed)`(?=\n\n)"
)


class Case:
    def __init__(self, root, package, path):
        os.environ.clear()
        os.environ.update(
            PATH=path, HOME=str(root), LC_ALL="C", TZ="UTC", TMPDIR=str(root),
            ISSUE_DEV_BIN=str(package), GOLDEN_FIXTURE="1", GIT_CONFIG_COUNT="0",
            GIT_CEILING_DIRECTORIES=str(root.parent), GIT_AUTHOR_DATE="2026-01-01T00:00:00Z", GIT_COMMITTER_DATE="2026-01-01T00:00:00Z",
        )
        self.root = root
        self.state, self.package, self.git = fixture.setup(root)
        self.base = self.rev_parse("main")
        self.head = self.base
        (root / "config-home/issue-dev/review.md").write_text("Review the fixture PR.\n")
        self.offsets, self.previous, self.nonces, self.transcript = {}, {}, {}, []

    def rev_parse(self, ref):
        return subprocess.check_output(["git", "-C", self.root / "remote", "rev-parse", ref], text=True).strip()

    def seed_pr_branch(self):
        remote = self.root / "remote"
        self.git("-C", remote, "switch", "-c", "issue-dev/issue-1")
        self.git("-C", remote, "-c", "user.name=Test", "-c", "user.email=test@example.test",
                 "commit", "--allow-empty", "-m", "fixture change")
        self.head = self.rev_parse("issue-dev/issue-1")
        self.git("-C", remote, "switch", "main")

    def normalize(self, text):
        text = text.replace(str(self.root), "$FIXTURE").replace(self.base, "$BASE").replace(self.head, "$HEAD")
        text = re.sub(r"(?<=起動確認 \(UTC\): )\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", "$START", text)
        return re.sub(r"(?<=issue-dev:blocked:)[0-9a-f]{32}(?= -->)", lambda m: self.nonce(m[0]), text)

    def normalize_write(self, body):
        # Bash and Go share the frozen delivery contract. Only Go adds this
        # bounded diagnostic block; its exact values are tested by Go fixtures.
        if body.endswith("\n<!-- issue-dev:status:initial -->"):
            body = INITIAL_DIAGNOSTIC.sub("", body, count=1)
        return self.normalize(body)

    def nonce(self, value):
        return self.nonces.setdefault(value, f"$NONCE{len(self.nonces) + 1}")

    def logs(self, name):
        path = self.root / name
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def delta(self, name):
        values = self.logs(name)
        before = self.offsets.get(name, 0)
        self.offsets[name] = len(values)
        return values[before:]

    def journal(self, number):
        return self.state / "jobs" / REPO / f"issue-{number}" / INITIAL_EVENT

    def seed_journal(self, number, line):
        path = self.journal(number)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(line + "\n")
        os.utime(path, (1, 1))  # Old age alone is never release evidence.

    def edit(self, fn):
        data = fixture.model(REPO)
        fn(data)
        fixture.write(fixture.model_file(REPO), data)

    def issues(self, *nodes):
        self.edit(lambda d: d.update(issues={str(i["number"]): i for i in nodes}, prs=[]))

    def tree(self, name):
        return self.state / "worktrees" / REPO / name

    @contextmanager
    def hold(self, path):
        path.parent.mkdir(parents=True, exist_ok=True)
        with path.open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            yield

    def durable_state(self):
        state = {}
        for path in sorted((self.state / "jobs" / REPO).glob("*/*")):
            role, name = path.parent.name, path.name
            if path.suffix == ".event":
                fields = path.read_text().split()
                if name == INITIAL_EVENT:
                    if len(fields) > 3 and re.fullmatch(r"[0-9a-f]{32}", fields[3]):
                        fields[3] = self.nonce(fields[3])
                    state[f"{role}/initial-event"] = fields
                else:
                    state.setdefault(f"{role}/other-events", []).append([self.normalize(f) for f in fields])
            elif name in {"initial-start", "review-start", "repair-start", "owned", "initial-abandoned",
                          "initial-completion-pending", "create-attempted"}:
                state[f"{role}/{name}"] = True
            elif role == "investigations" and name == "cursor":
                state[f"{role}/{name}"] = int(path.read_text())
            elif path.suffix == ".merge":
                decision = fixture.read(path)
                state[f"{role}/merge"] = [decision["status"], self.normalize(decision["head"])]
        for path in sorted((self.state / "worktrees" / REPO).glob("*")):
            status = subprocess.check_output(["git", "-C", path, "status", "--porcelain", "--ignored"], text=True)
            branch = subprocess.check_output(["git", "-C", path, "branch", "--show-current"], text=True).strip()
            state[f"worktrees/{path.name}"] = [branch or "detached", status.splitlines()]
        for path in sorted((self.state / "sessions" / REPO).glob("*")):
            state[f"sessions/{path.name}"] = True
        for key in state:
            if key.endswith("/other-events"):
                state[key].sort()
        return state

    def step(self, name, *args, stdin="", diagnostics=False, **env):
        result = subprocess.run([self.package, *args], cwd=self.root, env=os.environ | env, input=stdin, timeout=35,
                                capture_output=True, text=True)
        for boundary in ("unexpected-gh", "unexpected-git", "unexpected-pi"):
            unexpected = self.logs(boundary)
            if unexpected:
                raise AssertionError((name, boundary, unexpected, result.returncode))
        row = {"step": name, "exit": result.returncode}
        if result.stdout and args[0] not in {"run", "schedule-initial", "detect-pr"}:
            row["stdout"] = self.normalize(result.stdout)
        if diagnostics:
            row["stderr"] = self.normalize(result.stderr)
        # Keep the actual write target, payload and outcome; a sent merge
        # receipt is not the same thing as confirmed delivery.
        for key, values in {
            "writes": [[method, endpoint, self.normalize_write(body)] for method, endpoint, body in self.delta("writes")],
            "delivered": [[repo, n] for repo, n, _ in self.delta("status")],
            "pr reads": self.delta("pr-reads"),
            "changed PR reads": [[repo, n, self.normalize(head)] for repo, n, head in self.delta("changed-pr-reads")],
            "merge requests": [dict(args=[self.normalize(arg) for arg in call["args"]],
                                    receipts=[[status, self.normalize(head)] for status, head in call["receipts"]])
                               for call in self.delta("merge-requests")],
            "merge reports": [self.normalize(line) for line in (result.stdout + result.stderr).splitlines()
                              if line.startswith(("issue-dev merged ", "issue-dev merge not confirmed ",
                                                  "issue-dev merge deferred:"))],
        }.items():
            if values:
                row[key] = values
        for argv in self.delta("queued"):
            assert argv[0] == str(self.package) and re.fullmatch(r"[0-9a-f]{64}", argv[7]), argv
            row.setdefault("dispatches", []).append(argv[1:7] + argv[8:])
        for argv in self.delta("core"):
            index = argv.index("--name") + 1
            argv[index] = re.sub(r"^id-[0-9a-f]{24}$", "$WORKER", argv[index])
            row.setdefault("core", []).append([self.normalize(arg) for arg in argv])
        for start, head in zip(self.delta("pi-invocations"), self.delta("pi-revisions"), strict=True):
            row.setdefault("starts", []).append(dict(argv=[self.normalize(arg) for arg in start["argv"]],
                                                      cwd=self.normalize(start["cwd"]), head=self.normalize(head)))
        state = self.durable_state()
        changed = {k: state.get(k) for k in sorted(state.keys() | self.previous.keys())
                   if state.get(k) != self.previous.get(k)}
        self.previous = state
        if changed:
            row["state changes"] = changed
        self.transcript.append(row)

    def pr(self, *, number=87, draft=False, ci="SUCCESS", author=OWNER):
        head = self.head
        return dict(number=number, state="OPEN", isDraft=draft, author=author, headRefOid=head,
                    baseRefOid=self.base, headRefName="issue-dev/issue-1", baseRefName="main",
                    repository=dict(nameWithOwner=REPO, defaultBranchRef=dict(name="main", target=dict(oid=self.base))),
                    headRepository=dict(nameWithOwner=REPO), labels=conn([]), comments=conn([]),
                    closingIssuesReferences=conn([issue(REPO, 1)]), reviewThreads=conn([]),
                    mergeable="MERGEABLE", mergeStateStatus="CLEAN", reviewDecision="REVIEW_REQUIRED",
                    commits=dict(nodes=[dict(commit=dict(oid=head, committedDate="2026-01-01T00:00:00Z",
                                                        statusCheckRollup=dict(state=ci, contexts=conn([
                                                            dict(__typename="CheckRun", name="build",
                                                                 status="IN_PROGRESS" if ci == "PENDING" else "COMPLETED",
                                                                 conclusion=None if ci == "PENDING" else ci),
                                                        ]))))]))


def intake(c):
    c.step("unknown action", "unknown", diagnostics=True)
    c.step("wrong owner", "schedule-initial", "other/widget", diagnostics=True)
    c.step("not allowlisted", "schedule-initial", "yDog-1/elsewhere", diagnostics=True)
    c.step("bad issue JSON", "detect-issue", REPO, stdin="[", diagnostics=True)
    c.step("bad PR JSON", "detect-pr", REPO, stdin="not JSON", diagnostics=True)
    c.step("incomplete PR node", "detect-pr", REPO, stdin='{"number":87}', diagnostics=True)
    c.edit(lambda d: d.update(incomplete_prs=True))
    c.step("partial inventory", "schedule-initial", REPO, diagnostics=True)
    c.issues(issue(REPO, 1, labels=["agent:ready"], author=dict(OWNER, login="other")), issue(REPO, 2))
    c.edit(lambda d: d.pop("incomplete_prs"))
    c.step("untrusted author and missing label", "schedule-initial", REPO)
    (c.state / "enabled").unlink()
    c.step("shutdown skips detection even with invalid input", "detect-pr", REPO, stdin="[", diagnostics=True)
    c.step("shutdown rejects manual retry", "retry-issue", REPO, "1", diagnostics=True)
    c.step("shutdown rejects grant verification", "verify-autopilot", REPO, "50", "1", diagnostics=True)


def ordering(c):
    c.step("dependency incomplete", "verify-autopilot", REPO, "50", "2")
    c.step("not a direct child", "verify-autopilot", REPO, "50", "7")
    c.step("confirmed grant", "verify-autopilot", REPO, "50", "1")
    c.step("first child dispatched", "schedule-initial", REPO, QUEUE_ONLY="1")
    queued = c.logs("queued")[0][1:]
    (c.state / "enabled").unlink()
    c.step("queued worker after shutdown", *queued)
    (c.state / "enabled").touch()
    with c.hold(c.state / "jobs" / REPO / "initial.lock"):
        c.step("active repo reservation", "schedule-initial", REPO)
        c.step("queued worker cannot bypass lock", *queued)
    c.step("temporary fetch failure", *queued, FAIL_FETCH="1")
    c.step("duplicate delivery of stale dispatch", *queued)
    c.step("retry with fresh dispatch", "schedule-initial", REPO, PI_EXIT="7")
    # Model the durable boundary of a hard kill: an attempt reserved with no
    # exit. Existing integration tests also exercise actual process-group death.
    c.seed_journal(1, "2 started - - - 0 50 [] ordinary")
    c.step("restart reconciles uncertain attempt", "reconcile-issues", REPO)
    c.step("restart does not rerun", "schedule-initial", REPO)
    c.step("restart adopts already delivered status", "reconcile-issues", REPO)
    c.step("trusted local retry re-arms only", "retry-issue", REPO, "1")
    c.step("one re-armed Pi attempt", "schedule-initial", REPO)
    fixture.change_pr(REPO, 1, "OPEN")
    c.step("linked PR recovered", "reconcile-issues", REPO)
    c.step("open PR holds all parents", "schedule-initial", REPO)
    fixture.change_pr(REPO, 1, "MERGED")
    c.step("merge alone not completion", "reconcile-issues", REPO)
    c.step("still serialized", "schedule-initial", REPO)
    fixture.change_pr(REPO, 1, "MERGED", close=True)
    c.step("linked merge and issue completion", "reconcile-issues", REPO)
    c.step("dependent child now eligible", "schedule-initial", REPO, QUEUE_ONLY="1")


def legacy(c):
    c.issues(issue(REPO, 1), issue(REPO, 2, labels=["agent:ready"]))
    c.seed_journal(1, "1 future-format nonsense")
    c.step("unknown record fails closed", "schedule-initial", REPO)
    c.seed_journal(1, "1 blocked no-associated-pr 11111111111111111111111111111111 - 0")
    c.step("old compatible stop still reserves", "schedule-initial", REPO)
    c.step("old reservation is not a time-based lease", "schedule-initial", REPO)


def investigation(c):
    c.issues(issue(REPO, 1, labels=["agent:investigate"]),
             issue(REPO, 2, labels=["agent:ready", "agent:investigate"]),
             issue(REPO, 3, labels=["agent:investigate"], author=dict(OWNER, login="other")))
    c.step("conflicts never dispatch implementation", "schedule-initial", REPO)
    c.step("incomplete investigation queue", "schedule-investigations", REPO, INCOMPLETE_INVESTIGATION_QUEUE="1")
    c.step("status created but response lost", "schedule-investigations", REPO, LOSE_INVESTIGATION_RESPONSE="1")
    c.step("next candidate reports conflict", "schedule-investigations", REPO)
    c.step("restart adopts status without writing or starting", "schedule-investigations", REPO)
    c.edit(lambda d: d["issues"]["1"].update(blockedBy=conn([issue(REPO, 99)])))
    c.step("dependency hold updates same comment", "schedule-investigations", REPO)
    c.edit(lambda d: d["issues"].update({"4": issue(REPO, 4, labels=["agent:investigate"])}))
    c.step("ambiguous create without a visible comment", "schedule-investigations", REPO, DROP_INVESTIGATION_POST="1")
    c.step("must not replay ambiguous create", "schedule-investigations", REPO)


def review(c):
    c.issues(issue(REPO, 1))
    c.seed_pr_branch()
    (c.state / "merge-enabled").touch()
    for name, pr in [("foreign author", c.pr(author=dict(OWNER, login="other"))),
                     ("draft", c.pr(draft=True)), ("CI pending", c.pr(ci="PENDING"))]:
        c.step(name, "detect-pr", REPO, stdin=json.dumps(pr))
    pr = c.pr()
    c.edit(lambda d: d.update(prs=[pr]))
    c.step("bounded transient PR read", "detect", "pr", REPO, "87", QUEUE_ONLY="1", PR_BUSY_READS="1")
    c.step("review result, approval required", *c.logs("queued")[-1][1:],
           PI_RESULT=f"REVIEW-RESULT {c.head} NO-FINDINGS\nMERGE {c.head}")
    c.step("same revision does not replay", "detect-pr", REPO, stdin=json.dumps(pr))
    failed = c.pr(ci="FAILURE")
    c.edit(lambda d: d.update(prs=[failed]))
    c.step("failed CI selects repair, not review or merge", "detect-pr", REPO, stdin=json.dumps(failed), QUEUE_ONLY="1")
    pr.update(state="MERGED", closingIssuesReferences=conn([issue(REPO, 1, state="CLOSED")]))
    c.edit(lambda d: d.update(prs=[pr]))
    untracked = c.tree("pr-87") / "keep.txt"
    untracked.write_text("fixture-local data\n")
    c.step("reap preserves dirty merged worktree", "reap", REPO)
    assert untracked.read_text() == "fixture-local data\n"
    untracked.unlink()
    c.step("reap removes only clean managed worktree", "reap", REPO)
    c.step("reap is restart-safe", "reap", REPO)


def merge_boundary(c):
    c.issues(issue(REPO, 1))
    c.seed_pr_branch()
    (c.state / "merge-enabled").touch()

    def detect(name, number, *, approval="APPROVED", **env):
        pr = dict(c.pr(number=number), reviewDecision=approval)
        c.edit(lambda d: d.update(prs=[pr]))
        c.step(name, "detect-pr", REPO, stdin=json.dumps(pr), PI_RESULT=f"MERGE {c.head}", **env)

    detect("approved merge confirmed", 87, MERGE_RESPONSE="confirmed",
           MERGE_ENDPOINT=f"repos/{REPO}/pulls/87/merge", MERGE_SHA=c.head)
    detect("approval required: proposal only", 88, approval="REVIEW_REQUIRED")
    detect("approved but revision moved after proposal", 89, MERGE_CHANGED_HEAD=c.base)
    lost_response = dict(MERGE_RESPONSE="ambiguous", MERGE_ENDPOINT=f"repos/{REPO}/pulls/90/merge", MERGE_SHA=c.head)
    detect("approved merge request loses response", 90, **lost_response)
    # The simulated PR is still reported open and approved; a fresh process
    # must rely on the sent receipt, not on a change in the remote snapshot.
    detect("restart cannot replay the sent decision", 90, **lost_response)


CASES = (intake, ordering, legacy, investigation, review, merge_boundary)


def check_unexpected_pi(root, package, path):
    # Fault-inject a Pi start from the CLI's non-repository cwd and ignore the
    # mock's exit status before running the real, status-only command.
    root.mkdir()
    wrapper = root / "inject-pi"
    argv = ["--session-dir", str(root), "--session-id", "unexpected", "Work on yDog-1/widget Issue #1"]
    wrapper.write_text(f"#!{sys.executable}\n"
                       "import os, subprocess, sys\n"
                       f"subprocess.run({['pi', *argv]!r}, check=False, stderr=subprocess.DEVNULL)\n"
                       f"os.execv({str(package)!r}, [{str(package)!r}, *sys.argv[1:]])\n")
    wrapper.chmod(0o700)
    case = Case(root, wrapper, path)
    case.issues()
    name = "unexpected Pi start in investigation"
    try:
        case.step(name, "schedule-investigations", REPO)
    except AssertionError as error:
        assert error.args == ((name, "unexpected-pi", ["CalledProcessError"], 0),), error
        assert case.logs("pi-invocations") == [dict(argv=argv, cwd=str(root))]
        assert not case.logs("pi-revisions")
    else:
        raise AssertionError("negative control did not reject the unexpected Pi start")


def render(rows):
    return "".join(json.dumps(row, sort_keys=True, ensure_ascii=False) + "\n" for row in rows)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("package_bin", type=Path)
    parser.add_argument("--observe", choices=[case.__name__ for case in CASES], help="print one candidate transcript")
    args = parser.parse_args()
    package, path = args.package_bin.resolve(strict=True), os.environ["PATH"]
    # Choose the temporary root explicitly before dropping the inherited env.
    with tempfile.TemporaryDirectory() as scratch:
        for case in CASES:
            if args.observe and args.observe != case.__name__:
                continue
            root = Path(scratch) / case.__name__
            root.mkdir()
            session = Case(root, package, path)
            case(session)
            observed = render(session.transcript)
            if args.observe:
                print(observed, end="")
                return
            golden = Path(__file__).with_name("idd-golden") / f"{case.__name__}.jsonl"
            expected = render([json.loads(line) for line in golden.read_text().splitlines()])
            if expected != observed:
                diff = "".join(difflib.unified_diff(expected.splitlines(keepends=True), observed.splitlines(keepends=True),
                                                    fromfile=str(golden), tofile="observed"))
                raise SystemExit(diff)
        check_unexpected_pi(Path(scratch) / "negative-pi", package, path)
    print("idd packaged CLI golden contract and unexpected Pi negative control passed")


if __name__ == "__main__":
    main()
