"""Exercise Bash/Go handoffs on disposable state with the golden API fixtures."""
import hashlib
import importlib.util
import json
import os
import select
import signal
import subprocess
import sys
import tempfile
import time
from contextlib import suppress
from pathlib import Path


spec = importlib.util.spec_from_file_location("golden", Path(__file__).with_name("idd-golden.py"))
golden = importlib.util.module_from_spec(spec)
spec.loader.exec_module(golden)


def switch(case, binary):
    case.package = binary
    os.environ["ISSUE_DEV_BIN"] = str(binary)


def initial(case, bash, go):
    repo = golden.REPO
    case.issues(golden.issue(repo, 1, labels=["agent:ready"]))
    case.step("Bash runs Pi but finds no PR", "schedule-initial", repo)
    journal = case.journal(1)
    old = journal.read_text().split()
    assert old[:3] == ["1", "blocked", "no-associated-pr"]
    log, = journal.parent.glob("*-attempt-1.log")
    history = log.read_bytes()

    switch(case, go)
    case.step("Go delivers the Bash stop reason", "reconcile-issues", repo)
    assert journal.read_text().split()[:4] == old[:4]
    assert "/agent retry" in case.logs("writes")[-1][2]
    case.step("Go cannot replay the stopped attempt", "schedule-initial", repo)
    assert len(case.logs("pi-invocations")) == 1

    switch(case, bash)
    case.step("Bash adopts the Go delivery", "reconcile-issues", repo)
    adopted = journal.read_text().split()
    assert adopted[:4] == old[:4] and int(adopted[4]) > 0
    assert len(case.logs("writes")) == 2 and log.read_bytes() == history

    case.issues(golden.issue(repo, 1, state="CLOSED"), golden.issue(repo, 2, labels=["agent:ready"]))
    stopped = journal.read_bytes()
    receipt = journal.with_name("initial-normal-completion")
    # Receipt creation is covered by the Go controller test.
    proof = dict(IssueID="issue-1", PRID="pr-87", MergeOID="a" * 40, PR=87, RelatedPRs=[87])
    record = dict(version=1, repo=repo, issue=1, journal=hashlib.sha256(stopped).hexdigest(), proof=proof)
    completion = (json.dumps(record, separators=(",", ":")) + "\n").encode()
    receipt.write_bytes(completion)
    queued = case.logs("queued")
    case.step("Bash keeps the old reservation despite the Go receipt", "detect", "issue", repo, "2",
              diagnostics=True, QUEUE_ONLY="1")
    result = case.transcript[-1]
    assert result["exit"] == 0 and "initial implementation reserved by Issue #1" in result["stderr"], result
    assert case.logs("queued") == queued and len(case.logs("pi-invocations")) == 1
    assert journal.read_bytes() == stopped and receipt.read_bytes() == completion


def handoff(case, bash, go):
    # The dispatch token must remain valid across implementations.
    repo = golden.REPO
    case.issues(golden.issue(repo, 2, labels=["agent:ready"]))
    case.step("Bash queues one frozen dispatch", "schedule-initial", repo, QUEUE_ONLY="1")
    queued, = case.logs("queued")
    switch(case, go)
    case.step("Go consumes the Bash dispatch", *queued[1:], PI_EXIT="7")
    record = case.journal(2)
    assert record.read_text().split()[:3] == ["1", "started", "exited"]
    assert len(case.logs("pi-invocations")) == 1
    case.step("Go refuses the stale dispatch", *queued[1:])
    assert len(case.logs("pi-invocations")) == 1


def lost_delivery(case, bash, go):
    repo = golden.REPO
    case.issues(golden.issue(repo, 1, labels=["agent:investigate"]))
    case.step("Bash persists an ambiguous POST", "schedule-investigations", repo, DROP_INVESTIGATION_POST="1")
    receipt = case.state / "jobs" / repo / "investigation-1" / "create-attempted"
    assert receipt.is_file()
    switch(case, go)
    case.step("Go retains the receipt without replay", "schedule-investigations", repo, DROP_INVESTIGATION_POST="1")
    assert case.logs("dropped-investigation-post") == [1] and receipt.is_file()
    assert not case.logs("pi-invocations")


def pending_review(case, bash, go):
    repo = golden.REPO
    case.issues(golden.issue(repo, 1))
    case.seed_pr_branch()
    pr = case.pr()
    case.edit(lambda d: d.update(prs=[pr]))
    case.step("Bash queues review", "detect-pr", repo, stdin=json.dumps(pr), QUEUE_ONLY="1")
    assert case.transcript[-1]["exit"] == 0
    queued, = case.logs("queued")

    # Fail only the result comment, after Bash has persisted its result.
    gh = case.root / "bin/gh"
    original = gh.read_text()
    gh.write_text(original.replace("exec ",
        "if [[ $* == *issue-dev:review-result:* ]]; then exit 1; fi\nexec ", 1))
    case.step("Bash stages an undelivered review", *queued[1:],
              PI_RESULT=f"REVIEW-RESULT {case.head} NO-FINDINGS")
    gh.write_text(original)
    assert case.transcript[-1]["exit"] == 0
    pending = case.state / "jobs" / repo / "pr-87" / "review-result.pending"
    saved = json.loads(pending.read_text())
    assert saved["head"] == case.head and saved["baseOid"] == case.base
    assert saved["base"] == "main" and saved["headRef"] == "issue-dev/issue-1"
    assert saved["attempts"] == 1 and "issue-dev:review-result:" in saved["body"]
    event = pending.parent / (saved["event"] + ".event")
    history = event.read_bytes()
    assert history.split() == [b"1", b"done", b"result", case.head.encode()]
    logs = {p: p.read_bytes() for p in pending.parent.glob("*.log")}
    assert logs and len(case.logs("pi-invocations")) == 1
    assert not any("issue-dev:review-result:" in row[2] for row in case.logs("status"))

    switch(case, go)
    case.step("Go delivers Bash review", "detect-pr", repo, stdin=json.dumps(pr))
    assert case.transcript[-1]["exit"] == 0 and not pending.exists()
    assert event.read_bytes() == history
    assert all(p.read_bytes() == content for p, content in logs.items())
    results = [row for row in case.logs("status") if "issue-dev:review-result:" in row[2]]
    assert len(results) == 1 and case.head in results[0][2]
    case.step("Go does not replay review", "detect-pr", repo, stdin=json.dumps(pr))
    assert case.transcript[-1]["exit"] == 0
    assert len(case.logs("pi-invocations")) == 1
    assert [row for row in case.logs("status") if "issue-dev:review-result:" in row[2]] == results
    assert not case.logs("merge-requests")


def wait_for_mock_pi(output):
    """Read the mock Pi's process IDs with a deadline, even with partial output."""
    deadline = time.monotonic() + 25
    pending = b""
    while select.select([output], [], [], max(0, deadline - time.monotonic()))[0]:
        chunk = os.read(output.fileno(), 4096)
        if not chunk:
            break
        *lines, pending = (pending + chunk).split(b"\n")
        for line in lines:
            if line.startswith(b"MOCK PI STARTED "):
                return tuple(map(int, line.split()[-2:]))
        if time.monotonic() >= deadline:
            break
    raise AssertionError("worker did not emit the mock Pi handshake")


def assert_repair_locks_released(case, job_lock, reconcile_lock):
    assert job_lock.is_file() and reconcile_lock.is_file()
    deadline = time.monotonic() + 5
    while True:
        try:
            with case.hold(job_lock), case.hold(reconcile_lock):
                return
        except BlockingIOError:
            if time.monotonic() >= deadline:
                raise AssertionError("interrupted Bash repair still holds a lock") from None
            time.sleep(0.05)


def unfinished_repair(case, bash, go):
    repo = golden.REPO
    case.issues(golden.issue(repo, 1))
    case.seed_pr_branch()
    pr = case.pr(ci="FAILURE")
    case.edit(lambda d: d.update(prs=[pr]))
    case.step("Bash queues repair", "detect-pr", repo, stdin=json.dumps(pr), QUEUE_ONLY="1")
    assert case.transcript[-1]["exit"] == 0
    queued, = case.logs("queued")
    with subprocess.Popen([bash, *queued[1:]], cwd=case.root,
                          env=os.environ | {"HOLD_PI": "1", "ISSUE_DEV_TIMEOUT": "35s"},
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                          start_new_session=True) as worker:
        pi_group, pidfds = None, []
        try:
            pi_group, pi_pid = wait_for_mock_pi(worker.stdout)
            assert pi_group != worker.pid
            for pid in (pi_pid, pi_group):
                pidfds.append(os.pidfd_open(pid))
            assert case.logs("pi-revisions") == [case.head]
        finally:
            # Kill the Bash worker before Pi exits so Bash cannot record a result.
            with suppress(ProcessLookupError):
                os.killpg(worker.pid, signal.SIGKILL)
            try:
                worker.wait(timeout=5)
            finally:
                # GNU timeout and mock Pi are in a separate process group.
                if pi_group is not None:
                    with suppress(ProcessLookupError):
                        os.killpg(pi_group, signal.SIGKILL)
                try:
                    for fd in pidfds:
                        assert select.select([fd], [], [], 5)[0], "mock Pi or timeout did not exit"
                finally:
                    for fd in pidfds:
                        os.close(fd)
    assert worker.returncode == -signal.SIGKILL
    jobs = case.state / "jobs" / repo
    job = jobs / "issue-1"
    assert_repair_locks_released(case, job / "lock", jobs / "pr-87/reconcile.lock")
    events = {p: p.read_bytes() for p in job.glob("repair-*.event")}
    assert len(events) == 1 and b"started" in next(iter(events.values()))
    logs = {p: p.read_bytes() for p in job.glob("*.log")}
    assert logs
    switch(case, go)
    case.step("Go reconciles unfinished Bash repair", "detect-pr", repo, stdin=json.dumps(pr))
    case.step("Go does not restart repair", "detect-pr", repo, stdin=json.dumps(pr))
    assert all(row["exit"] == 0 for row in case.transcript[-2:])
    assert len(case.logs("pi-invocations")) == 1 and len(case.logs("queued")) == 1
    assert all(p.read_bytes() == content for p, content in events.items())
    assert all(p.read_bytes() == content for p, content in logs.items())


def uncertain_merge(case, bash, go):
    repo = golden.REPO
    case.issues(golden.issue(repo, 1))
    case.seed_pr_branch()
    (case.state / "merge-enabled").touch()
    pr = dict(case.pr(number=90), reviewDecision="APPROVED")
    case.edit(lambda d: d.update(prs=[pr]))
    env = dict(PI_RESULT=f"MERGE {case.head}", MERGE_RESPONSE="ambiguous",
               MERGE_ENDPOINT=f"repos/{repo}/pulls/90/merge", MERGE_SHA=case.head)
    case.step("Bash loses merge response", "detect-pr", repo, stdin=json.dumps(pr), **env)
    assert case.transcript[-1]["exit"] == 0
    requests = case.logs("merge-requests")
    assert len(requests) == 1 and ["sent", case.head] in requests[0]["receipts"]
    receipts = {p: p.read_bytes() for p in (case.state / "jobs" / repo / "pr-90").glob("*.merge")}
    assert len(receipts) == 1
    events = {p: p.read_bytes() for p in (case.state / "jobs" / repo / "pr-90").glob("*.event")}
    assert events
    logs = {p: p.read_bytes() for p in (case.state / "jobs" / repo / "pr-90").glob("*.log")}
    assert logs
    starts = case.logs("pi-invocations")
    assert len(starts) == 1
    switch(case, go)
    for name in ("Go reconciles uncertain merge", "Go does not retry merge"):
        case.step(name, "detect-pr", repo, stdin=json.dumps(pr), **env)
        assert case.transcript[-1]["exit"] == 0
    assert case.logs("merge-requests") == requests and case.logs("pi-invocations") == starts
    assert all(p.read_bytes() == content for p, content in (receipts | events).items())
    assert all(p.read_bytes().startswith(content) for p, content in logs.items())


def main():
    bash, go = (Path(arg).resolve(strict=True) for arg in sys.argv[1:])
    path = os.environ["PATH"]
    with tempfile.TemporaryDirectory() as scratch:
        for check in (initial, handoff, lost_delivery, pending_review, unfinished_repair, uncertain_merge):
            root = Path(scratch) / check.__name__
            root.mkdir()
            check(golden.Case(root, bash, path), bash, go)
    print("IDD Bash/Go state and handoff compatibility passed")


if __name__ == "__main__":
    main()
