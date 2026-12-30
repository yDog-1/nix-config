"""Read repair journals and decide admission; stdout is the controller protocol."""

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
HASH = re.compile(r"[0-9a-f]{64}")
OID = re.compile(r"[0-9a-f]{40}")


def evidence(value):
    keys = ("openThreads", "resolvedThreads", "failedChecks", "passedChecks")
    if not isinstance(value, dict) or set(value) != set(keys):
        raise ValueError("invalid repair evidence")
    for key in keys:
        ids = value[key]
        if not isinstance(ids, list) or any(not isinstance(i, str) or not i for i in ids):
            raise ValueError("invalid repair evidence IDs")
        if len(set(ids)) != len(ids):
            raise ValueError("ambiguous repair evidence IDs")
    if set(value["openThreads"]) & set(value["resolvedThreads"]) or set(value["failedChecks"]) & set(value["passedChecks"]):
        raise ValueError("contradictory repair evidence")
    return value


def progress(previous, current):
    return {f"thread:{i}" for i in set(previous["openThreads"]) & set(current["resolvedThreads"])} | {
        f"check:{i}" for i in set(previous["failedChecks"]) & set(current["passedChecks"])
    }


def journals(job, pr):
    events = {}
    for path in sorted(job.glob(f"repair-{pr}-*.event")):
        fingerprint = path.stem.removeprefix(f"repair-{pr}-")
        count, result, phase, head = path.read_text().split()
        if (not HASH.fullmatch(fingerprint) or count not in ("1", "2", "3") or not OID.fullmatch(head)
                or (result, phase) not in {("started", "prepare"), ("started", "pi"), ("started", "result"),
                                           ("started", "prepare-failed"), ("started", "exited"),
                                           ("done", "result"), ("blocked", "pi")}):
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


def decide(job, pr, event, snap, owner, now, configured_timeout):
    events, passes = journals(job, pr)
    total = sum(entry[0] for entry in events.values())
    head = snap["head"]

    def stop(reason, phase="dispatch", count=total):
        return {"reason": reason, "phase": phase, "count": count}

    counts = Counter(p["event"] for p in passes)
    admitted = Counter()
    credited = set()
    streak = 0
    recovered = False
    previous = None
    for p in passes:
        count, _, _, recorded_head = events.get(p["event"], (0, None, None, None))
        admitted[p["event"]] += 1
        expected = count - counts[p["event"]] + admitted[p["event"]]
        if p["attempt"] != expected or p["head"] != recorded_head or expected < 1:
            return stop("unknown-start", count=max(total, len(passes)))
        earned = progress(previous, p["evidence"]) - credited if previous is not None else set()
        if p["credited"] != sorted(earned):
            raise ValueError("invalid repair progress record")
        if p["ownerRetry"] is not None:
            if recovered or p["index"] != 1 or type(p["ownerRetry"]) is not int or p["ownerRetry"] < 1:
                raise ValueError("invalid legacy recovery record")
            recovered = True
        credited.update(earned)
        streak = 1 if earned else streak + 1
        previous = p["evidence"]

    count, result, phase, recorded_head = events.get(event, (0, "started", "dispatch", head))
    if head != recorded_head:
        raise ValueError("repair event doesn't match head")
    if any(entry[1] == "blocked" for entry in events.values()):
        return stop("manual-required", "pi", count or total)
    if any(entry[1] == "started" and entry[2] not in {"prepare-failed", "exited"} for entry in events.values()):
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
    legacy = total - len(passes) >= LEGACY_LIMIT
    if legacy and not recovered and not owner:
        return stop("repair-limit")
    if not event or result == "done":
        return {"reason": "idle"}
    current = evidence(snap["repairEvidence"])
    earned = progress(previous, current) - credited if previous is not None else set()
    if streak >= NO_PROGRESS_LIMIT and not earned:
        return stop("no-progress")
    duration = re.fullmatch(r"([1-9][0-9]{0,8})([smhd]?)", configured_timeout)
    if duration is None:
        return stop("repair-timeout-invalid")
    seconds = int(duration[1]) * {"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[duration[2]]
    return {
        "reason": "admit", "timeout": min(seconds, PASS_LIMIT, remaining),
        "reservation": {"index": len(passes) + 1, "event": event, "attempt": count + 1, "head": head,
                        "at": now, "evidence": current, "credited": sorted(earned),
                        "ownerRetry": owner if legacy and not recovered else None},
    }


def reserve(job, pr):
    record = json.load(sys.stdin)
    filename = job / f"repair-pass-{pr}-{record['index']:02}.json"
    # Reserve durably before the event write or execution. A torn or unmatched
    # reservation blocks admission; it is never replayed as a free attempt.
    with filename.open("x") as stream:
        json.dump(record, stream, separators=(",", ":"))
        stream.write("\n")
        stream.flush()
        os.fsync(stream.fileno())
    fd = os.open(job, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def main():
    if sys.argv[1] == "reserve":
        reserve(Path(sys.argv[2]), sys.argv[3])
        return
    job, pr, event, owner, timeout = sys.argv[1:]
    try:
        result = decide(Path(job), pr, event, json.load(sys.stdin), int(owner), int(time.time()), timeout)
    except (KeyError, TypeError, ValueError, OSError):
        result = {"reason": "repair-state-unknown", "phase": "unknown", "count": 0}
    print(json.dumps(result, separators=(",", ":")))


if __name__ == "__main__":
    main()
