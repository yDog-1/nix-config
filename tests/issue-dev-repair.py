import fcntl
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

runtime = Path(os.environ.get("SNAPSHOT_CONFIG", Path(__file__).resolve().parents[1] / "packages/idd/runtime"))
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

    def snapshot(self, *, failed=(), passed=(), head=None):
        return {"head": head or self.head, "repairEvidence": {
            "failedChecks": list(failed), "passedChecks": list(passed),
        }}

    def decide(self, signal, *, owner=0, timeout="60m", **evidence):
        return policy.decide(self.job, self.pr, signal, self.snapshot(**evidence), owner, self.now, timeout)

    def decide_cli(self, signal, *, snapshot=None):
        result = subprocess.run(
            [sys.executable, spec.origin, str(self.job), self.pr, signal, "1", "60m"],
            input=json.dumps(self.snapshot() if snapshot is None else snapshot),
            text=True, capture_output=True, check=True, timeout=10,
        )
        return json.loads(result.stdout)

    def reserve_cli(self, plan, *, check=True):
        return subprocess.run(
            [sys.executable, spec.origin, "reserve", str(self.job), self.pr],
            input=json.dumps(plan["reservation"]), text=True, capture_output=True, check=check, timeout=10,
        )

    def spend_cli(self, signal, snapshot):
        plan = self.decide_cli(signal, snapshot=snapshot)
        self.assertEqual(plan["reason"], "admit")
        self.reserve_cli(plan)
        receipt = plan["reservation"]
        self.event(signal, f"{receipt['attempt']} done result {receipt['head']}\n")
        return receipt

    def receipts(self):
        return {p.name: p.read_bytes() for p in self.job.glob(f"repair-pass-{self.pr}-*.json")}

    def event(self, signal, payload):
        path = self.job / f"repair-{self.pr}-{signal}.event"
        path.write_text(payload)
        return path

    def record(self, decision, outcome="done result"):
        self.assertEqual(decision["reason"], "admit")
        record = decision["reservation"]
        (self.job / f"repair-pass-{self.pr}-{record['index']:02}.json").write_text(json.dumps(record))
        if outcome:
            self.event(record["event"], f"{record['attempt']} {outcome} {record['head']}\n")
        self.now += 60

    def test_headless_completion_dedupes_only_its_exact_event(self):
        old, new = "1" * 64, "2" * 64
        path = self.event(old, "3 done\n")
        self.assertEqual(self.decide(old), {"reason": "idle"})
        self.assertEqual(self.decide(new)["reservation"]["attempt"], 1)
        self.assertEqual(path.read_text(), "3 done\n")

    def test_headless_completed_attempts_count_towards_the_mixed_legacy_cap(self):
        self.event("1" * 64, "3 done\n")
        self.event("2" * 64, f"3 done result {self.head}\n")
        final = self.event("3" * 64, "1 done\n")
        new = "4" * 64
        self.assertEqual(self.decide(new)["reason"], "admit")
        final.write_text("2 done\n")
        self.assertEqual(self.decide(new), {"reason": "repair-limit", "phase": "dispatch", "count": 8})
        self.record(self.decide(new, owner=1))
        self.assertEqual(self.decide("5" * 64)["reason"], "admit")
        self.assertEqual(final.read_text(), "2 done\n")

    def test_headless_start_stops_even_a_different_event_with_owner_retry(self):
        old, new = "1" * 64, "2" * 64
        self.event("3" * 64, "2 done\n")
        path = self.event(old, "1 started\n")
        for event in (old, new):
            with self.subTest(event=event):
                self.assertEqual(self.decide(event, owner=1), {
                    "reason": "unknown-start", "phase": "unknown", "count": 3,
                })
        self.assertEqual(path.read_text(), "1 started\n")

    def test_ambiguous_event_formats_fail_closed(self):
        for payload in ("0 done\n", "1 blocked\n", "1 done result\n", "1 started exited\n",
                        "1 done extra\n", "1\ndone\n", f"1 done result {self.head} extra\n"):
            with self.subTest(payload=payload):
                path = self.event("1" * 64, payload)
                self.assertEqual(self.decide_cli("2" * 64)["reason"], "repair-state-unknown")
                self.assertEqual(path.read_text(), payload)

    def test_cli_accepts_only_well_formed_ci_evidence(self):
        event = "1" * 64
        snapshot = self.snapshot(failed=["app:test"])
        self.assertEqual(self.decide_cli(event, snapshot=snapshot)["reason"], "admit")
        for evidence in (
            {"failedChecks": [], "passedChecks": [], "openThreads": [], "resolvedThreads": ["thread-1"]},
            {"failedChecks": []},
            {"failedChecks": "app:test", "passedChecks": []},
            {"failedChecks": ["app:test", "app:test"], "passedChecks": []},
            {"failedChecks": ["app:test"], "passedChecks": ["app:test"]},
        ):
            with self.subTest(evidence=evidence):
                self.assertEqual(self.decide_cli(event, snapshot={**snapshot, "repairEvidence": evidence}), {
                    "reason": "repair-state-unknown", "phase": "unknown", "count": 0,
                })

    def test_headless_event_cannot_reconcile_a_new_reservation(self):
        old = "1" * 64
        self.record(self.decide(old))
        self.event(old, "1 done\n")
        self.assertEqual(self.decide(old)["reason"], "unknown-start")
        self.assertEqual(self.decide("2" * 64, owner=1)["reason"], "unknown-start")

    def test_retryable_new_phase_requires_a_reservation(self):
        for phase in ("prepare-failed", "exited"):
            with self.subTest(phase=phase):
                self.event("1" * 64, f"1 started {phase} {self.head}\n")
                self.assertEqual(self.decide("2" * 64, owner=1)["reason"], "unknown-start")

    def test_only_confirmed_recovery_counts_once(self):
        self.record(self.decide("1" * 64, failed=["app:test"]), "done result")
        self.record(self.decide("2" * 64, passed=["app:other"]))
        self.record(self.decide("3" * 64, failed=["app:test"]))
        recovered = self.decide("4" * 64, passed=["app:test"], head="b" * 40)
        self.assertEqual(recovered["reservation"]["credited"], ["check:app:test"])
        self.record(recovered)
        self.record(self.decide("5" * 64, failed=["app:test"]))
        repeated = self.decide("6" * 64, passed=["app:test"], head="c" * 40)
        self.assertEqual(repeated["reservation"]["credited"], [])
        self.record(repeated)
        self.assertEqual(self.decide("7" * 64)["reason"], "no-progress")

    def test_same_head_recovery_does_not_reset_the_streak(self):
        self.record(self.decide("1" * 64, failed=["app:test"]))
        same_head = self.decide("2" * 64, passed=["app:test"], failed=["app:another"])
        self.assertEqual(same_head["reservation"]["credited"], [])
        self.record(same_head)
        self.record(self.decide("3" * 64, passed=["app:another"]))
        self.assertEqual(self.decide("4" * 64)["reason"], "no-progress")

    def test_cli_remembers_blocked_and_idle_failures_across_heads(self):
        b, c = "b" * 40, "c" * 40
        red = self.snapshot(failed=["app:X", "app:Y"])
        for signal in "123":
            self.spend_cli(signal * 64, red)
        before = self.receipts()
        self.assertEqual(self.decide_cli("4" * 64, snapshot=self.snapshot(
            head=b, failed=["app:X", "app:Y"],
        ))["reason"], "no-progress")
        # Even a signal-free observation establishes the same-HEAD rerun.
        self.decide_cli("", snapshot=self.snapshot(head=b, failed=["app:Y"], passed=["app:X"]))
        for head in (b, c):
            with self.subTest(head=head):
                self.assertEqual(self.decide_cli("5" * 64, snapshot=self.snapshot(
                    head=head, failed=["app:Y"], passed=["app:X"],
                ))["reason"], "no-progress")
        self.assertEqual(self.receipts(), before)
        # An independent recovery on a changed HEAD is still creditable.
        d = "d" * 40
        receipt = self.spend_cli("6" * 64, self.snapshot(head=d, passed=["app:X", "app:Y"]))
        self.assertEqual(receipt["credited"], ["check:app:Y"])
        self.assertEqual(receipt["evidence"], {"failedChecks": [], "passedChecks": ["app:Y"]})
        self.assertEqual(self.decide_cli("7" * 64, snapshot=self.snapshot(head=d))["reason"], "admit")

    def test_diagnostics_distinguish_same_head_rerun_and_different_target(self):
        target = {"repositoryId": "R_fixture", "prId": "PR_fixture", "issueId": "I_fixture"}
        red = {**self.snapshot(failed=["fixture-secret-check"]), **target}
        green = {**self.snapshot(passed=["fixture-secret-check"]), **target}
        self.spend_cli("1" * 64, red)
        second = self.spend_cli("2" * 64, green)
        self.assertEqual(second["credited"], [])
        self.assertEqual(second["priorProgress"], {
            "head": self.head, "reason": "same-head", "decision": "not-adopted",
            "recovered": 1, "credited": 0, "target": second["target"],
        })
        third = self.spend_cli("3" * 64, red)
        self.assertEqual(third["priorProgress"]["reason"], "no-check-recovery")
        foreign = {**green, "head": "b" * 40, "prId": "PR_other"}
        stop = self.decide_cli("4" * 64, snapshot=foreign)
        self.assertEqual(stop["reason"], "no-progress")
        self.assertEqual(stop["timeline"][-1]["progress"]["target"], "")
        self.assertNotIn("fixture-secret-check", json.dumps(stop))

    def test_cli_cancelled_checks_mask_reruns_but_are_not_failure_proof(self):
        cancelled = "app:cancelled"
        cancelled_snapshot = {**self.snapshot(failed=["app:X"]), "repairNonPassingChecks": [cancelled]}
        receipt = self.spend_cli("1" * 64, cancelled_snapshot)
        self.assertEqual(receipt["evidence"]["failedChecks"], ["app:X"])
        b, c = "b" * 40, "c" * 40
        plan = self.decide_cli("2" * 64, snapshot=self.snapshot(head=b, passed=[cancelled]))
        self.assertEqual(plan["reservation"]["credited"], [])

        self.decide_cli("", snapshot={**self.snapshot(head=b), "repairNonPassingChecks": ["app:X"]})
        self.decide_cli("", snapshot=self.snapshot(head=b, passed=["app:X"]))
        plan = self.decide_cli("2" * 64, snapshot=self.snapshot(head=c, passed=["app:X"]))
        self.assertEqual(plan["reservation"]["credited"], [])
        self.assertEqual(plan["reservation"]["evidence"]["passedChecks"], [])

    def test_cli_reserve_rechecks_red_observed_after_admission(self):
        self.spend_cli("1" * 64, self.snapshot(failed=["app:X"]))
        b = "b" * 40
        plan = self.decide_cli("2" * 64, snapshot=self.snapshot(head=b, passed=["app:X"]))
        self.assertEqual(plan["reservation"]["credited"], ["check:app:X"])
        before = self.receipts()
        self.decide_cli("", snapshot=self.snapshot(head=b, failed=["app:X"]))
        self.assertNotEqual(self.reserve_cli(plan, check=False).returncode, 0)
        self.assertEqual(self.receipts(), before)

    def test_cli_reserve_rechecks_rerun_observed_on_another_head(self):
        self.spend_cli("1" * 64, self.snapshot(failed=["app:X"]))
        b, c = "b" * 40, "c" * 40
        self.decide_cli("", snapshot=self.snapshot(head=b, failed=["app:X"]))
        plan = self.decide_cli("2" * 64, snapshot=self.snapshot(head=c, passed=["app:X"]))
        self.assertEqual(plan["reservation"]["credited"], ["check:app:X"])
        before = self.receipts()
        self.decide_cli("", snapshot=self.snapshot(head=b, passed=["app:X"]))
        self.assertNotEqual(self.reserve_cli(plan, check=False).returncode, 0)
        self.assertEqual(self.receipts(), before)

    def test_cli_observation_overflow_never_reenables_credit(self):
        for signal in "123":
            self.spend_cli(signal * 64, self.snapshot(failed=["app:X"]))
        before = self.receipts()
        for i in range(1, 66):
            self.decide_cli("", snapshot=self.snapshot(head=f"{i:040x}", failed=["app:Y"]))
        self.assertEqual(self.decide_cli("4" * 64, snapshot=self.snapshot(
            head="b" * 40, passed=["app:X"],
        ))["reason"], "no-progress")
        self.assertEqual(self.receipts(), before)

    def test_cli_observation_check_overflow_disables_even_unrelated_credit(self):
        self.spend_cli("1" * 64, self.snapshot(failed=["app:X"]))
        self.decide_cli("", snapshot=self.snapshot(
            head="b" * 40, failed=[f"app:other-{i}" for i in range(257)],
        ))
        plan = self.decide_cli("2" * 64, snapshot=self.snapshot(head="c" * 40, passed=["app:X"]))
        self.assertEqual(plan["reservation"]["credited"], [])
        self.assertEqual(plan["reservation"]["evidence"]["passedChecks"], [])
        self.reserve_cli(plan)

    def test_cli_observation_lock_or_bad_state_never_reserves(self):
        plan = self.decide_cli("1" * 64)
        path = self.job / f"repair-observed-{self.pr}.json"
        with path.with_suffix(".lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            self.assertNotEqual(self.decide_cli("1" * 64)["reason"], "admit")
            self.assertNotEqual(self.reserve_cli(plan, check=False).returncode, 0)
            self.assertEqual(self.receipts(), {})
        staged = path.with_suffix(".tmp")
        staged.write_text('{"version":1,')
        self.assertEqual(self.decide_cli("1" * 64)["reason"], "repair-state-unknown")
        self.assertNotEqual(self.reserve_cli(plan, check=False).returncode, 0)
        self.assertEqual(self.receipts(), {})
        staged.unlink()
        for broken_state in ('{"version":1,', '{"version":2,"heads":{},"reruns":[]}'):
            with self.subTest(broken_state=broken_state):
                path.write_text(broken_state)
                self.assertEqual(self.decide_cli("1" * 64)["reason"], "repair-state-unknown")
                self.assertNotEqual(self.reserve_cli(plan, check=False).returncode, 0)
                self.assertEqual(self.receipts(), {})
                self.assertEqual(path.read_text(), broken_state)

    def test_start_budget_is_independent_of_progress(self):
        for n in range(24):
            self.record(self.decide(f"{n:064x}", head=f"{n:040x}", failed=[f"check-{n}"],
                                    passed=[f"check-{n - 1}"] if n else []))
        self.assertEqual(self.decide("a" * 64, passed=["check-23"], owner=1)["reason"], "repair-start-budget")

    def test_time_window_does_not_roll_forward_with_progress(self):
        first = self.now
        self.record(self.decide("1" * 64, failed=["app:test"], timeout="3h"))
        self.now = first + 48 * 60 * 60 - 3
        next_pass = self.decide("2" * 64, passed=["app:test"], head="b" * 40, timeout="3h")
        self.assertEqual(next_pass["timeout"], 3)
        self.now += 3
        self.assertEqual(self.decide("2" * 64, passed=["app:test"], owner=1)["reason"], "repair-time-budget")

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

    def test_unknown_start_timeline_includes_reservation_without_event(self):
        event, next_signal = (n * 64 for n in "12")
        snap = self.snapshot()
        self.spend_cli(event, snap)
        self.event(event, f"1 started exited {self.head}\n")
        self.reserve_cli(self.decide_cli(event, snapshot=snap))
        before = self.receipts()
        result = self.decide_cli(next_signal, snapshot=snap)
        self.assertEqual(result["reason"], "unknown-start")
        self.assertEqual(result["count"], 2)
        self.assertEqual(result["timeline"], [
            {"index": 1, "event": event, "attempt": 1, "head": self.head},
            {"index": 2, "event": event, "attempt": 2, "head": self.head},
        ])
        self.assertEqual(self.receipts(), before)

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
