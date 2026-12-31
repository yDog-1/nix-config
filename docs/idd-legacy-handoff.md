# Diagnose the legacy IDD handoff

This diagnostic is for the first move from an unenrolled IDD deployment to the
generation protocol. It does not enroll a deployment, reconcile a job, release a
reservation, or let the queue resume. If you cannot independently prove that the
legacy deployment is fenced and drained, leave automation stopped.

## Inspect one target in an offline copy

Use a synthetic fixture during development. For a separately authorized
investigation, use a preserved, private evidence copy, not the live IDD state
directory. The export path and evidence entries must not be symlinks. Use an
export you own so Linux can open the records without updating their access times.
Record which host, deployment revision, repository, and collection
window the copy represents. Keep the original bytes and filenames. Do not redact
or edit the copy used to classify evidence. Logs can contain private repository
contents, so review any material before sharing it.

```text
issue-dev inspect-legacy-copy /absolute/export OWNER/REPO ISSUE [PR [REPAIR_EVENT]]
```

The export uses the old state layout. With no `REPAIR_EVENT`, the command
inspects the initial attempt under `jobs/OWNER/REPO/issue-ISSUE/`. With a PR
number and full repair event hash, it inspects that repair event for the same
issue. The repair journal is `repair-PR-REPAIR_EVENT.event` in the issue job;
its `repair-start` receipt is in the corresponding `pr-PR` job. Legacy start
receipts and per-attempt logs are read as evidence, never created or updated.
The optional files at the export root are captures, not IDD state records:

- `herdr.json`: terminal inventory from the pinned `hc ls --json --label
issue-dev.managed=true`. The diagnostic reports terminal entries in the capture
  and cannot verify the capture's scope. A correctly collected nonempty inventory
  shows visible work but does not identify an exact attempt. An empty inventory does not establish absence
  of pending requests, other processes, or workers outside the listing. The
  diagnostic never calls `hc`. A separate collector must account for the fact
  that `hc` can autostart Core.
- `pr.json`: the existing normalized `pr_snapshot` output for the requested
  `PR` and repository. The diagnostic checks that the capture reports a trusted
  merge and that its PR number and linked issue match the supplied numbers. It
  checks only the syntax of the head OID. It cannot verify the expected repository
  or revision, or authenticate the capture's provenance. A reviewer must verify
  those against the original remote evidence. Even a verified remote result
  applies only to that target. It never proves worker exit, worker start, or
  settlement of an earlier handoff.

The diagnostic reads selected entries twice and rejects differences it sees.
Matching reads do not establish that the original state was stable, that the
copy was complete, or that no changes occurred between observations. No files
are created. An interrupted copy is not an empty deployment. A generation marker
puts the copy outside legacy scope. If `generation/` exists without a recognized
`current`, preserve it as potentially interrupted or unsupported generation
state. Do not remove it or enroll again to clear the condition.

Exit code `0` means the diagnostic finished, including when evidence is missing
or inconclusive. `1` means the copy could not be consistently inspected or has a
generation marker or directory. `2` means invalid arguments. No output or exit
status is suitable as scripted approval. The handoff report is always blocked.

## Interpret the attempt record

- A repair `started prepare-failed` phase and a matching complete event log
  can establish a recorded pre-invocation failure. The full event hash comes
  from the filenames. The repair journal identifies the PR, attempt count,
  and head. The log header must match the repository, issue, event prefix, and
  attempt count. The supported Bash and Go writers record that phase on paths
  that do not invoke Pi. The log corroborates the attempt, but its text is not
  independent proof of the code path. A matching Pi start receipt contradicts
  this conclusion. A known `prepare-failed` does not free a reservation or
  authorize a retry. It also does not prove all worker cleanup completed.
- An initial `started exited` record can follow either a preflight failure or a
  nonzero Pi result. The attempt log carries child output on both paths. An
  exact preflight-looking line or a nonzero worker footer cannot distinguish
  them. A matching `initial-start` or `repair-start` records a Pi start, not an
  exit. A missing or unbound receipt leaves uncertainty. Keep the historical
  record even if a later attempt or PR succeeded.
- A legacy `N started` record with no phase means the attempt outcome is unknown.
  Preserve the record. Do not synthesize a success receipt or retry the attempt.
  A reused session name, an old timestamp, an idle lock, or a missing process
  does not prove exit. If a log, journal, or capture is missing, contradictory,
  or unsupported, record the limitation and stop.

## Why legacy quiescence cannot be certified here

The poll timer and service cover only the scheduled dispatch path. An inactive
service does not prove that manual commands, a previously invoked `ghron` hook,
or an old launcher cannot still submit work. Disabling the switches blocks some
paths at their next check, not a submitter already past its last check. The old
Bash and Go deployments without the generation protocol do not honor
`generation/`. The new enrollment command checks
that `enabled` is absent and records the new deployment. A successful enrollment
is not evidence of a legacy fence, an empty queue, or completed workers.

The pinned Herdr Core v0.1.23 sends a spawn request before waiting for a reply
(`api/run.rs`, `runtime.rs`). A delayed acceptance can outlive the client or its
public listing entry. `hc ls` lists available terminals. Core prunes entries and
can omit failed remote inventory (`api.rs`). The Holder's drain operation is for
one Holder, not a global submission fence. Core can still route to a current
Holder (`holder.rs`, `runtime.rs`). Stopping Core kills workers rather than
proving that they finalized. None of these facilities establishes that all
accepted requests are accounted for and cannot later start. Neither repeated
empty listings nor vanished worker processes close that gap.

## Requirements for a separate future handoff

A valid proposal must show all of the following before a keeper authorizes any
host operation:

1. An enforceable fence on **every** legacy submitter, with independent evidence
   for the timer, poll service and hooks, manual callers, and old launchers.
   Hold the fence continuously through the handoff. Account for requests sent
   before it, including replies lost at acceptance, and for workers through
   post-Pi reconciliation and final record writes. If any request can still
   start or any worker can still write, the proposal is blocked.
2. A consistent, reviewable inventory taken under that fence. Bind observations
   to the deployment, job, exact attempt and revision where known, and the
   original evidence bytes. Preserve journals, receipts, reservations, logs,
   worktrees, and unrelated jobs. Recheck consistency under the same fence
   before the operation. A changed record, broken fence, or interrupted
   preparation invalidates the review. Keep automation stopped and preserve the
   evidence. Do not replay a launch or external action to prove what happened.
3. Independently reviewed, enforceable target holds for unresolved outcomes.
   The proposed mechanism must prevent those targets and attempts from being
   selected by ordinary scheduling, explicit retry, repair recovery, or result
   adoption while unresolved. A copy or review note alone is not a hold. Do not
   mark them successful, clear their reservations, reset their attempt budgets,
   or loosen the existing `unknown-start`, `repair-state-unknown`, review,
   merge, retry, generation-lock, or authorization gates. Do not dispatch an
   unrelated target to test queue safety.

Neither the continuous fence nor the unresolved-target holds are implemented by
this diagnostic. There is no enrollment or resume procedure here, including
when one repair has good no-start evidence or GitHub shows a merged PR. If the
legacy deployment cannot supply the missing proof, record the gap and leave
both enrollment and dispatch stopped. Any future migration implementation,
host activation, and resumption require separate review and explicit keeper
authorization.
