import importlib.util
import json
import os
import tempfile
import unittest
from pathlib import Path

runtime = Path(os.environ.get("SNAPSHOT_CONFIG", Path(__file__).resolve().parents[1] / "packages/issue-dev/runtime"))
spec = importlib.util.spec_from_file_location("policy", runtime / "repair-policy.py")
policy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(policy)


class RepairSafety(unittest.TestCase):
    pr = "87"
    head = "a" * 40
    now = 1_800_000_000

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.job = Path(scratch.name)

    def decide(self, signal, *, open=(), resolved=(), failed=(), passed=(), owner=0, timeout="60m"):
        snap = {"head": self.head, "repairEvidence": {
            "openThreads": list(open), "resolvedThreads": list(resolved),
            "failedChecks": list(failed), "passedChecks": list(passed),
        }}
        return policy.decide(self.job, self.pr, signal, snap, owner, self.now, timeout)

    def record(self, decision, outcome="done result"):
        self.assertEqual(decision["reason"], "admit")
        record = decision["reservation"]
        (self.job / f"repair-pass-{self.pr}-{record['index']:02}.json").write_text(json.dumps(record))
        if outcome:
            (self.job / f"repair-{self.pr}-{record['event']}.event").write_text(
                f"{record['attempt']} {outcome} {record['head']}\n"
            )
        self.now += 60

    def test_only_confirmed_recovery_counts_once(self):
        self.record(self.decide("1" * 64, failed=["app:test"]), "done result")
        self.record(self.decide("2" * 64, passed=["app:other"]))
        self.record(self.decide("3" * 64, failed=["app:test"]))
        recovered = self.decide("4" * 64, passed=["app:test"])
        self.assertEqual(recovered["reservation"]["credited"], ["check:app:test"])
        self.record(recovered)
        self.record(self.decide("5" * 64, failed=["app:test"]))
        repeated = self.decide("6" * 64, passed=["app:test"])
        self.assertEqual(repeated["reservation"]["credited"], [])
        self.record(repeated)
        self.assertEqual(self.decide("7" * 64)["reason"], "no-progress")

    def test_starts_and_time_are_independent_of_progress(self):
        for n in range(24):
            self.record(self.decide(f"{n:064x}", open=[str(n)], resolved=[str(n - 1)]))
        self.assertEqual(self.decide("a" * 64, resolved=["23"], owner=1)["reason"], "repair-start-budget")

    def test_time_window_does_not_roll_forward_with_progress(self):
        first = self.now
        self.record(self.decide("1" * 64, open=["thread"], timeout="3h"))
        self.now = first + 48 * 60 * 60 - 3
        next_pass = self.decide("2" * 64, resolved=["thread"], timeout="3h")
        self.assertEqual(next_pass["timeout"], 3)
        self.now += 3
        self.assertEqual(self.decide("2" * 64, resolved=["thread"], owner=1)["reason"], "repair-time-budget")

    def test_event_limit_and_manual_stop(self):
        same = "1" * 64
        for _ in range(3):
            self.record(self.decide(same), "started exited")
        self.assertEqual(self.decide(same)["reason"], "attempt-limit")
        (self.job / f"repair-{self.pr}-{same}.event").write_text(f"3 blocked pi {self.head}\n")
        self.assertEqual(self.decide("2" * 64, owner=1)["reason"], "manual-required")

    def test_interruption_between_reservation_and_event_write(self):
        self.record(self.decide("1" * 64), None)
        self.assertEqual(self.decide("1" * 64)["reason"], "unknown-start")
        self.assertEqual(self.decide("2" * 64, owner=1)["reason"], "unknown-start")

    def test_interruption_after_event_write(self):
        self.record(self.decide("1" * 64), "started prepare")
        self.assertEqual(self.decide("1" * 64)["reason"], "unknown-start")
        self.assertEqual(self.decide("2" * 64, owner=1)["reason"], "unknown-start")

    def test_unset_and_invalid_timeouts_never_produce_unbounded_pass(self):
        self.assertEqual(self.decide("1" * 64)["timeout"], 3600)
        self.assertEqual(self.decide("1" * 64, timeout="7d")["timeout"], 3600)
        for value in ("", "0", "garbage"):
            self.assertEqual(self.decide("1" * 64, timeout=value)["reason"], "repair-timeout-invalid")


if __name__ == "__main__":
    unittest.main()
