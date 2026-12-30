"""Exercise Bash/Go handoffs on disposable state with the golden API fixtures."""
import importlib.util
import os
from pathlib import Path
import sys
import tempfile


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


def main():
    bash, go = (Path(arg).resolve(strict=True) for arg in sys.argv[1:])
    path = os.environ["PATH"]
    with tempfile.TemporaryDirectory() as scratch:
        for check in (initial, handoff, lost_delivery):
            root = Path(scratch) / check.__name__
            root.mkdir()
            check(golden.Case(root, bash, path), bash, go)
    print("IDD Bash/Go state and handoff compatibility passed")


if __name__ == "__main__":
    main()
