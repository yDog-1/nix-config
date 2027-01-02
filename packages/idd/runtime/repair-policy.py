"""Read repair journals and decide admission; stdout is the controller protocol."""

import fcntl
import hashlib
import json
import os
import re
import sys
import time
from collections import Counter
from pathlib import Path

ATTEMPTS_PER_EVENT = 3
NO_PROGRESS_LIMIT = 3
START_LIMIT = 24
WINDOW = 48 * 60 * 60
PASS_LIMIT = 60 * 60
LEGACY_LIMIT = 8
OBSERVED_HEAD_LIMIT = 64
OBSERVED_CHECK_LIMIT = 256
OBSERVED_BYTES = (OBSERVED_HEAD_LIMIT + 1) * (OBSERVED_CHECK_LIMIT * 67 + 64) + 128
HASH = re.compile(r"[0-9a-f]{64}")
OID = re.compile(r"[0-9a-f]{40}")
RETRYABLE_PHASES = {"prepare-failed", "exited"}
EVENT_STATES = {("started", phase) for phase in {"prepare", "pi", "result"} | RETRYABLE_PHASES} | {
    ("done", "result"), ("blocked", "pi"),
}


def check_ids(ids):
    if not isinstance(ids, list) or any(not isinstance(i, str) or not i for i in ids):
        raise ValueError("invalid repair evidence IDs")
    distinct = set(ids)
    if len(distinct) != len(ids):
        raise ValueError("ambiguous repair evidence IDs")
    return distinct


def evidence(value):
    if not isinstance(value, dict) or set(value) != {"failedChecks", "passedChecks"}:
        raise ValueError("invalid repair evidence")
    if check_ids(value["failedChecks"]) & check_ids(value["passedChecks"]):
        raise ValueError("contradictory repair evidence")
    return value


def progress(previous, current):
    if previous["head"] == current["head"]:
        return set()
    return {f"check:{i}" for i in set(previous["evidence"]["failedChecks"]) & set(current["evidence"]["passedChecks"])}


def journals(job, pr):
    events = {}
    for path in sorted(job.glob(f"repair-{pr}-*.event")):
        fingerprint = path.stem.removeprefix(f"repair-{pr}-")
        record = path.read_text().splitlines()
        fields = record[0].split() if len(record) == 1 else []
        if (not HASH.fullmatch(fingerprint) or len(fields) not in (2, 4)
                or fields[0] not in ("1", "2", "3")):
            raise ValueError("invalid repair event")
        count, result = fields[:2]
        # Before #84 the repair worker wrote only count and started/done.
        if len(fields) == 2 and result in {"started", "done"}:
            phase, head = "unknown", None
        elif len(fields) == 4 and (result, fields[2]) in EVENT_STATES and OID.fullmatch(fields[3]):
            phase, head = fields[2:]
        else:
            raise ValueError("invalid repair event")
        events[fingerprint] = (int(count), result, phase, head)
    passes = []
    for index, path in enumerate(sorted(job.glob(f"repair-pass-{pr}-*.json")), 1):
        record = json.loads(path.read_text())
        if (path != job / f"repair-pass-{pr}-{index:02}.json" or record["index"] != index
                or not HASH.fullmatch(record["event"]) or not OID.fullmatch(record["head"])
                or type(record["at"]) is not int or record["at"] <= 0
                or type(record["attempt"]) is not int or not 1 <= record["attempt"] <= ATTEMPTS_PER_EVENT
                or (passes and record["at"] < passes[-1]["at"])):
            raise ValueError("invalid repair reservation")
        evidence(record["evidence"])
        passes.append(record)
    return events, passes


def diagnostic_target(snap):
    ids = [snap.get(key) for key in ("repositoryId", "prId", "issueId")]
    if all(isinstance(i, str) and re.fullmatch(r"[A-Za-z0-9_=-]{1,128}", i) for i in ids):
        return hashlib.sha256(":".join(ids).encode("ascii")).hexdigest()
    return ""


def decision_evidence(previous, current, raw, earned, credited):
    recovered = (set(previous["evidence"]["failedChecks"]) & set(raw["passedChecks"]))
    if earned:
        reason = "ci-recovered"
    elif previous["head"] == current["head"] and recovered:
        reason = "same-head"
    elif not recovered:
        reason = "no-check-recovery"
    elif progress(previous, current) & credited:
        reason = "already-credited"
    else:
        reason = "ineligible-check-evidence"
    return {"head": current["head"], "reason": reason, "recovered": len(recovered), "credited": len(earned),
            "decision": "adopted" if earned else "not-adopted"}


def decide(job, pr, event, snap, owner, now, configured_timeout, raw=None):
    events, passes = journals(job, pr)
    total = sum(entry[0] for entry in events.values())
    legacy = total - len(passes) >= LEGACY_LIMIT
    head = snap["head"]

    timeline = []

    def stop(reason, phase="dispatch", count=total):
        result = {"reason": reason, "phase": phase, "count": count}
        if raw is not None and timeline:
            result["timeline"] = timeline
        return result

    counts = Counter(p["event"] for p in passes)
    admitted = Counter()
    credited = set()
    streak = 0
    recovered = False
    previous = None
    def timeline_row(p):
        return {key: p[key] for key in ("index", "event", "attempt", "head")}

    for offset, p in enumerate(passes):
        count, _, recorded_phase, recorded_head = events.get(p["event"], (0, None, None, None))
        admitted[p["event"]] += 1
        expected = count - counts[p["event"]] + admitted[p["event"]]
        if p["attempt"] != expected or p["head"] != recorded_head or expected < 1:
            # An unmatched retry may make an earlier attempt of the same
            # event fail this check. Display the entire unverified suffix.
            timeline.extend(map(timeline_row, passes[offset:]))
            return stop("unknown-start", count=max(total, len(passes)))
        earned = progress(previous, p) - credited if previous is not None else set()
        if p["credited"] != sorted(earned):
            raise ValueError("invalid repair progress record")
        if p["ownerRetry"] is not None:
            if (recovered or not legacy or type(p["ownerRetry"]) is not int or p["ownerRetry"] < 1
                    or (expected == count and recorded_phase == "prepare-failed")):
                raise ValueError("invalid legacy recovery record")
            recovered = True
        if previous is not None:
            # This decision compares two policy observations, not worker exits.
            # Old reservations lack raw observations; don't invent those facts.
            fallback = {"head": p["head"], "reason": "legacy-evidence", "decision": "unknown"}
            saved = p.get("priorProgress")
            if (isinstance(saved, dict) and saved.get("head") == p["head"]
                    and saved.get("credited") == len(earned) and saved.get("target") == previous.get("target")
                    and saved.get("target") == p.get("target")):
                timeline[-1]["progress"] = saved
            else:
                timeline[-1]["progress"] = fallback
        timeline.append(timeline_row(p))
        credited.update(earned)
        streak = 1 if earned else streak + 1
        previous = p

    count, result, phase, recorded_head = events.get(event, (0, "started", "dispatch", head))
    # A headless completion only dedupes its exact fingerprint, which already
    # includes the HEAD. Reservations above still require an explicit match.
    if recorded_head is not None and head != recorded_head:
        raise ValueError("repair event doesn't match head")
    if any(entry[1] == "blocked" for entry in events.values()):
        return stop("manual-required", "pi", count or total)
    # Retryable phases were introduced with reservations, never by V1 repair.
    if any(state == "started" and (stage not in RETRYABLE_PHASES or fingerprint not in counts)
           for fingerprint, (_, state, stage, _) in events.items()):
        return stop("unknown-start", "unknown")
    if result == "started" and count >= ATTEMPTS_PER_EVENT:
        return stop("attempt-limit", phase, count)
    if total >= START_LIMIT:
        return stop("repair-start-budget")
    if passes and now < passes[-1]["at"]:
        return stop("repair-state-unknown")
    remaining = passes[0]["at"] + WINDOW - now if passes else WINDOW
    if remaining <= 0:
        return stop("repair-time-budget")
    if legacy and not recovered and not owner:
        return stop("repair-limit")
    if not event or result == "done":
        return {"reason": "idle"}
    current = evidence(snap["repairEvidence"])
    earned = progress(previous, {"head": head, "evidence": current}) - credited if previous is not None else set()
    diagnostic = None
    if previous is not None and raw is not None:
        diagnostic = decision_evidence(previous, {"head": head, "evidence": current}, raw, earned, credited)
        target = diagnostic_target(snap)
        diagnostic["target"] = target if target == previous.get("target") else ""
    if streak >= NO_PROGRESS_LIMIT and not earned:
        if diagnostic is not None:
            timeline[-1]["progress"] = diagnostic
        return stop("no-progress")
    duration = re.fullmatch(r"([1-9][0-9]{0,8})([smhd]?)", configured_timeout)
    if duration is None:
        return stop("repair-timeout-invalid")
    seconds = int(duration[1]) * {"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[duration[2]]
    reservation = {"index": len(passes) + 1, "event": event, "attempt": count + 1, "head": head,
                   "at": now, "evidence": current, "credited": sorted(earned),
                   "ownerRetry": owner if legacy and not recovered else None}
    if raw is not None:
        reservation["target"] = diagnostic_target(snap)
    if diagnostic is not None:
        reservation["priorProgress"] = diagnostic
    return {"reason": "admit", "timeout": min(seconds, PASS_LIMIT, remaining), "reservation": reservation}


def observation_path(job, pr):
    return job / f"repair-observed-{pr}.json"


def unique_fields(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("ambiguous repair observation fields")
    return result


def read_observations(path):
    if path.with_suffix(".tmp").exists():
        raise ValueError("interrupted repair observation write")
    with path.open("rb") as stream:
        payload = stream.read(OBSERVED_BYTES + 1)
    if len(payload) > OBSERVED_BYTES:
        raise ValueError("oversize repair observation state")
    state = json.loads(payload, object_pairs_hook=unique_fields)
    if (not isinstance(state, dict) or set(state) != {"version", "heads", "reruns"}
            or type(state["version"]) is not int or state["version"] != 1):
        raise ValueError("unknown repair observation format")
    heads, reruns = state["heads"], state["reruns"]

    def valid_ids(ids):
        return (isinstance(ids, list) and len(ids) <= OBSERVED_CHECK_LIMIT
                and all(isinstance(item, str) and HASH.fullmatch(item) for item in ids)
                and len(set(ids)) == len(ids))

    if heads is None and reruns == []:
        return state
    if (not isinstance(heads, dict) or len(heads) > OBSERVED_HEAD_LIMIT or not valid_ids(reruns)
            or any(not OID.fullmatch(head) or not ids or not valid_ids(ids) for head, ids in heads.items())):
        raise ValueError("invalid repair observation state")
    return state


def check_hash(check):
    return hashlib.sha256(check.encode("utf-8")).hexdigest()


def observe(state, head, nonpassing, passing):
    heads = state["heads"]
    if heads is None:
        return state
    old_failed = set(heads.get(head, ()))
    failed = old_failed | {check_hash(check) for check in nonpassing}
    reruns = set(state["reruns"]) | (old_failed & {check_hash(check) for check in passing})
    if (len(failed) > OBSERVED_CHECK_LIMIT or len(reruns) > OBSERVED_CHECK_LIMIT
            or (failed and head not in heads and len(heads) >= OBSERVED_HEAD_LIMIT)):
        # Never evict evidence to make room. Overflow permanently disables credit.
        return {"version": 1, "heads": None, "reruns": []}
    if failed:
        heads = {**heads, head: sorted(failed)}
    return {"version": 1, "heads": heads, "reruns": sorted(reruns)}


def eligible_evidence(state, head, current):
    heads = state["heads"]
    passed = []
    if heads is not None:
        excluded = set(state["reruns"]) | set(heads.get(head, ()))
        passed = [check for check in current["passedChecks"] if check_hash(check) not in excluded]
    return {**current, "passedChecks": passed}


def write_json(path, value):
    with path.open("x") as stream:
        json.dump(value, stream, separators=(",", ":"))
        stream.write("\n")
        stream.flush()
        os.fsync(stream.fileno())


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def observe_and_decide(job, pr, event, snap, owner, timeout):
    head = snap["head"]
    if not OID.fullmatch(head):
        raise ValueError("invalid observed HEAD")
    current = evidence(snap["repairEvidence"])
    # Cancelled checks can mask a rerun but cannot prove a previous failure.
    nonpassing = set(current["failedChecks"]) | check_ids(snap.get("repairNonPassingChecks", []))
    passing = current["passedChecks"]
    if nonpassing.intersection(passing):
        raise ValueError("contradictory repair observation")
    job.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = observation_path(job, pr)
    with path.with_suffix(".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        try:
            previous = read_observations(path)
        except FileNotFoundError:
            previous = None
        # Without a ledger, a preexisting reservation means past observations
        # are unknown. Keep counting attempts, but do not revive progress credit.
        if previous is None:
            heads = None if any(job.glob(f"repair-pass-{pr}-*.json")) else {}
            initial = {"version": 1, "heads": heads, "reruns": []}
        else:
            initial = previous
        state = observe(initial, head, nonpassing, passing)
        if state != previous:
            staged = path.with_suffix(".tmp")
            write_json(staged, state)
            staged.replace(path)
            sync_directory(job)
        snap = {**snap, "repairEvidence": eligible_evidence(state, head, current)}
        return decide(job, pr, event, snap, owner, int(time.time()), timeout, raw=current)


def reserve(job, pr):
    record = json.load(sys.stdin)
    head, index = record["head"], record["index"]
    current = evidence(record["evidence"])
    if not OID.fullmatch(head) or type(index) is not int or not 1 <= index <= START_LIMIT:
        raise ValueError("invalid repair reservation")
    path = observation_path(job, pr)
    with path.with_suffix(".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        state = read_observations(path)
        if eligible_evidence(state, head, current) != current:
            raise ValueError("repair observation changed since admission")
        # Reserve durably before the event write or execution. A torn or unmatched
        # reservation blocks admission; it is never replayed as a free attempt.
        write_json(job / f"repair-pass-{pr}-{index:02}.json", record)
        sync_directory(job)


def main():
    if sys.argv[1] == "reserve":
        try:
            reserve(Path(sys.argv[2]), sys.argv[3])
        except (KeyError, TypeError, ValueError, OSError, RecursionError) as error:
            print(f"repair reservation refused: {error}", file=sys.stderr)
            return 2
        return 0
    job, pr, event, owner, timeout = sys.argv[1:]
    try:
        result = observe_and_decide(Path(job), pr, event, json.load(sys.stdin), int(owner), timeout)
    except (KeyError, TypeError, ValueError, OSError, RecursionError):
        result = {"reason": "repair-state-unknown", "phase": "unknown", "count": 0}
    print(json.dumps(result, separators=(",", ":")))
    return 0


if __name__ == "__main__":
    sys.exit(main())
