# IDD implementation and tests

The Nix package `idd` installs `issue-dev`. Go owns dispatch, worker lifetime,
locking, and journal transitions. The GitHub CLI adapters use the existing
GraphQL queries and `github.jq` normalizer. The repair budget uses the existing
`repair-policy.py`.

The package reads state in place. It does not convert or clear records. The same
nonblocking `flock` files protect both implementations. An unrecognized journal
is not permission to start again. An unconfirmed merge request keeps its `sent`
receipt, so a later process cannot send the same request again.

Merge receipts (`.event.merge`) from either controller must be regular files
and at most 8 MiB, including the trailing newline if present. Go checks the same
limit before replacing a receipt. An invalid or oversized existing receipt is
left untouched and does not authorize a merge. If you encounter one, keep it
in place and verify the PR's state on GitHub before deciding how to proceed;
do not delete it to retry an uncertain merge.

## Initial implementation diagnostics

Go records a separate local diagnostic for each initial attempt, including
across an explicit retry. The existing initial journal still controls all
scheduling and stop decisions. Diagnostics distinguish the observed stage, the
last independently verified checkpoint (worktree preparation), Pi's process
outcome, and the outcome of matching an implementation PR on GitHub. A zero
exit does not verify a check, code changes, or a PR. Worker reports and local
check output are not checkpoint evidence. A missing child wait result is
`unobserved`, not proof of a crash or a timeout.

The per-attempt `initial-diagnostic-*.json` receipts keep the exit-time PR
observation separate from the latest verified reconciliation observation.
Reconciliation can discover a PR later without changing the recorded process
outcome. New stopped/waiting statuses include only the bounded diagnostic
codes; they never copy local logs, paths, or worker output. Previously sent
blocked notices are not reissued to add diagnostics. The Bash controller and
older journal records do not provide this evidence.

## Read-only target diagnosis (v1)

`controller.Engine.Diagnose` is an internal evaluator for one Issue in the
engine's already-authorized repository. It is not a CLI command, GitHub report,
or an input to recovery. It reads an enrolled generation manifest, the enable
switch, the exact Issue's journal and current diagnostic, and handoff metadata
for PRs identified by verified same-target evidence. It does not take or create
locks, scan other jobs or worker claims, run the compatibility adapter, dispatch,
or call `reconcile-issues`. Missing state stays missing.

A caller may supply a read-only `DiagnosisSource` for current external facts. It
must return the exact target and a stable revision binding for positive facts
or a verified absence. Provide normal completion only from the existing
independent `github.Client.NormalCompletion` proof. Provide a live worker only
from a verified observation of that exact worker; a process ID, start receipt,
or unbound claim is insufficient. The generation claim files are randomly
named, so this slice does not search them to guess a match. Unavailable sources
may leave individual facts unknown. Controller availability is supplied
independently of the on-disk operator switch. A missing enable marker in an
existing readable state root means disabled, not that the controller is down.

The evaluator compares two external samples and two local samples, including
file identities, change times, the bytes of parsed entries, and inventory
classifications. It checks exact Issue and PR directory metadata before and
after enumerating and inspecting entries. A change or conflict defers the
result; matching samples are observations, not a lock,
transaction, or guarantee that nothing will change afterward. The output
contains only version, Issue number and bounded codes, not source revisions,
identities, hashes, paths, raw errors, worker output, or credentials.

| Reason code                                                                           | Meaning                                                                                                    |
| ------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| `invalid-target`                                                                      | The requested repository or Issue does not match the authorized scope.                                     |
| `observation-unavailable`, `snapshot-changed`, `snapshot-conflict`                    | A read failed, observations changed, or evidence disagreed. Do not combine those samples.                  |
| `schema-missing`, `legacy-or-unenrolled`, `schema-unsupported`, `generation-mismatch` | State is missing, not enrolled, unsupported, or belongs to another known controller generation.            |
| `initial-event-missing`, `initial-event-unsupported`, `attempt-evidence-unavailable`  | The target journal or attempt diagnostic cannot supply a fact. Do not infer exit or reconstruct the event. |
| `execution-record-present`, `local-execution-unknown`, `worker-not-verified`          | A handoff marker exists, the local inventory is incomplete, or the worker could not be verified.           |
| `remote-evidence-incomplete`, `controller-unavailable`, `operator-disabled`           | Remote evidence is incomplete, the controller is independently unavailable, or execution is switched off.  |

`process_exit`, `implementation_checkpoint`, and `managed_pr_at_exit` come from
the validated ordinary initial attempt receipt, not from current GitHub
status. For explicit retries those facts remain `unknown` with
`attempt-evidence-unavailable`: attempt counts can repeat, the retry cursor is
not a unique identity, and an old receipt can survive behind the current
pointer. The observer neither clears that pointer nor rewrites history. The
current `managed_pr` and `normal_session_completion` are separate facts.
`execution_records: pending` describes an observed marker, not a live worker;
`none-observed` covers only supported markers in the verified inventory and
never proves settlement. If the proof omits a PR recorded in the Issue journal,
the observer does not read that directory or treat the inventory as complete.
`reservation: blocked` or `reservation-recorded`
reports the target's own journal, not whether another Issue owns the repository
slot. A normal-completion or abandonment marker is not verified local
settlement. In all cases this result supplies no authority to reconcile or retry.

## Verified normal-session completion

Go can recognize that an issue with a stopped IDD initial attempt was completed
by a separate session. This path does not admit a managed PR, resume the old
worker, mark the journal `complete` or abandoned, or authorize dispatch.

Go requires GitHub to show that the issue is closed as completed and that the
PR named by the latest closure is an owner-authored PR from the same repository.
The PR must have merged into the default branch and be linked to that exact
issue for closure. The closure timeline and the linked and managed-branch PR
inventories must be complete and consistent. Go also checks for competing
work, live or unverified workers, and unsettled local handoffs or receipts.

As a historical example, a read-only GitHub query for
[issue #104](https://github.com/yDog-1/nix-config/issues/104) returned a latest
`ClosedEvent` with [PR #114](https://github.com/yDog-1/nix-config/pull/114) as the
closer. The issue's `closedByPullRequestsReferences(includeClosedPrs: true)`
included PR #114, and the PR's `closingIssuesReferences` listed issue #104.
The plain cross-reference from PR #114 had `willCloseTarget: false`. A plain
cross-reference or a mention in the PR text does not prove closure. The GitHub
query establishes historical closure, not settlement on the host.

### Journal compatibility

Go adds an `initial-normal-completion` record beside the initial journal under
the existing repository, issue, and related PR locks. The record binds the
GitHub evidence to a digest of the exact stopped journal bytes. If a matching
`initial-start` receipt is still pending, Go uses the existing stopped-attempt
status rules to settle it before recording normal completion. GitHub closure
does not establish worker exit. Go retains the stopped journal, lock files,
worktree, and historical receipts. Repeating reconciliation with the same
evidence does not rewrite the record.

Go checks the record against the current journal, GitHub evidence, and local
settlement before treating the reservation as settled. Missing, incomplete,
or conflicting evidence leaves the reservation in place. Check the controller
log for the reported blocker. Do not delete or edit the journal or the evidence
record to clear a blocker. The old Bash controller ignores
`initial-normal-completion`. On rollback, ordinary scheduling still sees the
old reservation. Bash retains its original explicit-retry rules and does not
verify normal-session completion.

### Validate a future authorized host activation without dispatching #105

Use the offline checks below for implementation work. Do not activate Home
Manager or run `issue-dev` against real host state as part of that work.

1. After the change is merged and the keeper explicitly authorizes host
   activation and reconciliation, have the keeper pause `issue-dev-poll.timer`
   before activation. Wait for any running `issue-dev-poll.service` to finish.
   Confirm that polling stays paused after activation. The poll runs
   `schedule-initial` immediately after `reconcile-issues`, even if
   reconciliation fails.
2. Record the journal bytes and inventory the worktree and receipts for #104.
   Find the journal under `jobs/yDog-1/nix-config/issue-104` in the IDD state
   directory. Record the baseline job files and worker activity for #105 without
   invoking the scheduler.
3. Only within the authorized maintenance window, run
   `issue-dev reconcile-issues yDog-1/nix-config` with the activated Go runner.
   This command is not a dry run and is not scoped to #104. It runs the
   repository's existing issue reconciliation, which can publish status or act
   on authorized retries. It may also reconcile PR receipts. If those effects
   are outside the authorization, stop before running it.
4. Check for the `verified normal-session completion by PR #114` log and the
   `initial-normal-completion` record for #104. Confirm that the record matches
   the stopped journal. If reconciliation settled a pending `initial-start`,
   the stopped journal's notice fields are the only journal fields that can
   change. Confirm that the worktree and historical receipts remain intact.
   If the controller defers reconciliation, keep the reservation and report the
   blocker. A zero exit status alone does not prove that reconciliation ran or
   that #104 settled.
5. Compare the job files and worker activity for #105 against the baseline.
   Do not run `schedule-initial` to test the slot. The offline
   `TestNormalCompletionReleasesQueuedReservation` test checks that #105 no
   longer sees #104 as a blocker after verified settlement, without dispatching
   a worker. Keep polling paused until the keeper separately authorizes
   scheduling.

## Synthetic investigation executor

The Go executor is opt-in through the internal `controller.ExecuteInvestigation`
entry point. No scheduler, CLI, service, or model provider calls it. The existing
`schedule-investigations` path continues to report `sandbox-unavailable`; it
never falls back to Pi or reserves an implementation slot.

The trusted caller must supply a repository allowlist, a separate backend and
model selection, and out-of-band approval for one repository, Issue, full source
commit ID, and SHA-256 digest of the exact snapshot bytes. The executor hashes a
single bounded byte projection supplied by the caller. It does not fetch a commit,
read a checkout, unpack an archive, or establish the provenance of the projection;
the approver is responsible for verifying the projection against that commit.
Admission uses the existing owner, open Issue, label, associated-PR and dependency
checks and re-reads the Issue before launch. GitHub metadata stays in the controller.

The `synthetic-echo-v1` and `synthetic-report-v1` adapters are compiled into the
static `libexec/idd-investigator-worker`. They treat bytes as data, returning a
bounded echo or structured synthetic report. Neither exposes tools or providers
to the input. Each run has
its own namespaces and random investigation job ID. The sandbox sees only its
read-only executable, a minimal runtime environment, and the approved bytes on
stdin. It gets no checkout, writable mount, `/proc`, tools, credentials, other
job state, or controller authentication. Stderr is discarded. Network namespace
isolation and seccomp deny socket creation and `io_uring`. The worker is limited
to 64 KiB of input, 4 KiB of output, one CPU second, 1 GiB of virtual address space,
16 file descriptors and 16 Go threads. The launcher also enforces a two-second
wall deadline and cancels the dedicated launch process group, including during
Bubblewrap setup. The sandbox cannot leave that group; Bubblewrap also uses
parent-death and PID namespace cleanup. Partial output is discarded on failure.

This requires non-root x86-64 Linux with Bubblewrap, unprivileged user namespaces,
PID/network/IPC/UTS/cgroup and mount namespaces, nested user namespace disabling,
and seccomp. Both executable paths must be absolute and come from a trusted,
immutable deployment (e.g. the Nix store). Unsupported configuration fails
closed. The boundary shares the Linux kernel; it is not a VM and is not designed
to run user-supplied native code or plugins. Real snapshot acquisition, scheduled
execution and live provider access are not enabled. A real model/provider path
needs a separately approved design, credentials and network policy that do not
reuse the controller's authority.

The ordinary Go suite does not exercise kernel isolation. The separate
`investigation-isolation` PR job checks out the exact PR head and runs the
packaged static worker and synthetic fixtures as a non-root user in a disposable
Linux guest without a network interface. Its build log identifies the revision
and records each required test: controller admission and snapshot identity,
denied access and bounded output, cancellation during namespace setup with
observed cleanup, hard resource limits, and validated reports from the packaged worker to a
mocked GitHub Issue and PR. Missing or skipped tests fail the
VM check. To reproduce from a clean checkout of the same revision:

```sh
result=$(nix build --no-link --print-out-paths .#lib.iddInvestigationCheck)
nix log "$result"
```

## Synthetic report delivery and recovery

`controller.DeliverInvestigationReport` is an internal opt-in entry point only.
There is no new CLI, Home Manager switch, or scheduler wiring. The managed
`investigation = "status-only"` setting is unchanged. A trusted test or caller
must set `InvestigationReportConfig.Enabled`, supply the allowlist and approval
above, and select `synthetic-report-v1` with the packaged Bubblewrap and worker
paths. Use only the verified #109 isolation configuration. If the sandbox cannot
run successfully, no report is delivered. The GitHub adapter stays in the
controller; the isolation check uses a mock and needs no GitHub credentials.

V1 accepts only canonical, closed-vocabulary JSON. The controller verifies evidence
against the pinned projection and binds the result to the approved repository,
Issue, source commit and projection SHA-256. The fixture checks only its opening
line; it is not a real model's analysis of a repository. Published text is rendered
from fixed phrases and the pin. No worker text, raw logs, snapshot excerpts, or local
paths are published or journaled. The controller rechecks admission before POSTing
only to the originating Issue. It does not close the Issue or act on the report.

The private state journal is under `STATE/investigation-reports/`, separate from
preflight receipts, implementation reservations, and review. Its JSON records the
pin, GitHub Issue ID, run start and attempt times, validation verdict, POST intent
sequence (`post_attempts`), known absences (`confirmed_absent_through`), and the
confirmed `comment_id`, if any. Each POST intent gets a unique `receipt`, saved
before POST and included in the comment marker. `confirmed-no-delivery` is not
success; invalid, failed, and interrupted attempts never publish or silently
rerun. The controller confirms delivery only by reading the exact owner-authored
body with the outstanding intent's marker from that Issue. A crash or lost
response can leave `delivery-uncertain`, even when GitHub did not get the request.

For an unresolved delivery:

1. Keep the original journal and pin. Reinvoke the same internal entry point with
   `ConfirmAbsentAttempt` unset. It reads the exact Issue and adopts one matching
   owner comment with the outstanding intent's marker. A preexisting report
   without a matching intent is a conflict, not proof of delivery. An absent,
   conflicting, or duplicate receipt does not authorize a retry. Do not edit the
   journal or add a marker to a comment.
2. If authoritative request evidence independently proves that the current POST
   attempt did **not** create a comment, a trusted operator may call with
   `ConfirmAbsentAttempt` set to that exact journal's `post_attempts` value. The
   controller checks the Issue and comments again, records confirmed absence,
   rechecks admission, and claims a new intent before one possible POST. A stale
   attempt number cannot authorize a retry. If the call stops after recording
   absence but before claiming the new intent, the ordinary entry point can
   resume without another attestation.
3. A missing comment, timeout, or lost HTTP response is not proof of absence. If
   the result still cannot be verified, leave it unresolved and escalate to the
   owner. Do not delete receipts, synthesize success, or resend by hand.

## Synthetic PR investigation intake

On an existing PR, post this exact single-line conversation comment as `yDog-1`
(no Markdown wrapper, extra lines, or edit):

```text
/agent investigate-pr OWNER/REPO #PR HEAD_SHA BASE_SHA synthetic-projection-v1
```

`OWNER/REPO` must match the approved spelling, `#PR` is the decimal PR number
(e.g. `#81`), and both SHAs are full lowercase 40-digit commit IDs. The only
scope is the first-line predicate on the approved synthetic projection, not a
checkout or an arbitrary instruction. No comments other than the exact
request are interpreted as investigation commands.

Posting a comment is not enough. An explicit trusted caller must use
`controller.DeliverPRInvestigationReport` with an enabled synthetic report
configuration, repository allowlist, and independent pins for the PR number
and GitHub node ID, request comment node ID, HEAD, default base ref and commit,
scope, and projection bytes (via the existing approval digest). In this entry
point, `Approval.Issue` carries the PR number for the shared executor; it does
not select a linked Issue. The PR must be open, owner-authored, and same-repository,
with the current default branch as its base. Its base OID and the live default
branch tip must both equal the pin. A bounded GitHub read verifies the authenticated
owner and the original, unedited, visible owner comment on that PR. A duplicate
matching owner request, mismatched identity, or incomplete reply (including a
conversation over 100 comments) blocks admission. Issue intake is unchanged.

The PR path shares the isolated worker, canonical report validation, and durable
POST/receipt handling. It uses a separate PR journal per HEAD under
`STATE/investigation-reports/`, with a lock shared by all HEADs of the PR. The
journal binds the exact authorization and projection. A same-HEAD repeat does
not rerun or repost, and a new comment or base alone cannot replace that HEAD's
journal. A changed HEAD needs a new request and approval; it never replays or
settles the previous HEAD's intent. A conflicting or missing delivery receipt
never authorizes automatic reposting. Use the same recovery rules as for Issues,
with the original, still-current PR request and journal. If the target changed
and delivery cannot be reconciled, leave the old intent unresolved.

The controller rechecks admission before launch, before the single comment POST,
and when reading back the receipt. Launch and POST require fewer than 100
conversation comments so the report itself fits in the bounded read. Read-only
admission and reconciliation still accept a complete page of 100 comments,
including a report that filled the last slot. GitHub does not make the comment
POST conditional on HEAD or comment count: a concurrent revision change or a
conversation growing beyond the read limit can still leave delivery uncertain.
The fixed report names the approved PR, HEAD, base, scope, and request. There
is no new scheduler, live provider, CLI, implementation, repair, review,
merge, or status-change path.

## Evidence-only verification (synthetic)

An owner can request verification on an open owner-authored Issue or same-repository
PR with one original, unedited conversation comment (no code fence or extra text):

```text
/agent verify-issue OWNER/REPO #ISSUE DEFAULT_SHA synthetic-fixtures-v1 fixture-coverage,refusal-behavior ATTEMPT_KEY FIXTURE_PATH FIXTURE_SHA256
/agent verify-pr OWNER/REPO #PR HEAD_SHA BASE_SHA synthetic-fixtures-v1 fixture-coverage,refusal-behavior ATTEMPT_KEY FIXTURE_PATH FIXTURE_SHA256
```

Use full lowercase commit IDs for revisions. In the same comment, name the
reviewed regular fixture under `tests/` as `FIXTURE_PATH` and its 64-digit lowercase
SHA-256 as `FIXTURE_SHA256` (hash the exact blob bytes, including any final newline).
Choose a fresh 32-digit lowercase hex `ATTEMPT_KEY` for each independently
authorized request, even on the same SHA.
An Issue pins the current default branch tip; its dependencies must be verified
complete. A PR pins its current HEAD and its base, which must be the current
default branch and tip. The request author, repository owner, and authenticated
account must all be `yDog-1`. A missing, edited, minimized, or duplicate exact
owner request, stale target, or incomplete comment listing blocks admission. At most 100 comments can be verified, and there must be room for the
report before launch and POST.

The comment alone does not start anything. Copy its pins into a private local
JSON configuration file owned by the invoking Unix user (mode `0600` or `0400`),
and call the packaged launcher explicitly. The file opts in locally but does
not independently authenticate the operator: processes sharing a Unix UID can
access or replace such configuration. Only the verified GitHub owner comment
authorizes the exact revision, profile, path, and digest. Another fixture at
the same commit needs a new owner request.

```sh
issue-dev verify-evidence yDog-1/example /absolute/private/verification.json
```

For example (replace all IDs, SHAs, paths, and keys with the actual pins):

```json
{
  "version": 1,
  "enabled": true,
  "request": {
    "kind": "pr",
    "repo": "yDog-1/example",
    "number": 42,
    "target_id": "PR_example",
    "request_id": "IC_example",
    "attempt_key": "0123456789abcdef0123456789abcdef",
    "revision": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "base_ref": "main",
    "base": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
    "profile": "synthetic-fixtures-v1",
    "categories": "fixture-coverage,refusal-behavior",
    "evidence_path": "tests/verification-fixture.json",
    "fixture_sha256": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
  },
  "git_dir": "/absolute/local/example/.git"
}
```

For an Issue, set `kind` to `issue`, use the Issue's number and node ID and its
original comment's node ID, use the default tip as `revision`, and omit `base`.
Use a trusted local Git object database that already contains the commit. The
controller reads a regular `tests/` blob at that SHA, not a worktree file, checks
its exact bytes against `fixture_sha256` (including any final newline), and
never fetches a missing object, checks out source, or follows a fixture symlink.
The repository allowlist, automation enable switch, and managed generation still
apply. The launcher supplies the packaged worker and Bubblewrap; the local
configuration cannot specify a command, tool, provider, or executable path. The command is
not wired to the scheduler or GitHub events.

The reviewed profile calls 18 fixed positive controls (`fixture-01` through
`fixture-18`) and one `refusal-control` using an in-memory simulated protocol.
The fixture is compact canonical JSON with `replies` (18 positions) and `refusal`,
in that order. Each reply is `null` (missing) or an object with `after_ticks`,
`status`, and `body` in that order. For example, the wire body for an accepted
`fixture-01` response is `{"request_id":"fixture-01","lease":"synthetic-lease"}`
(encoded as the JSON string `body`, with status 200). A known refusal requires
status 403 and a body such as
`{"request_id":"refusal-control","error":"policy_denied"}` for the matching
control. Replies after two simulated ticks, with the wrong request ID, or with
unrecognized bodies or statuses cannot prove an outcome. A synthetic pass needs
all 18 acceptances plus a known refusal; missing or ambiguous evidence is
incomplete, and a known contradictory reply is a synthetic code defect. This
runs no product code or real service requests. Missing isolation or worker
failure is an environment failure. Invalid output is not published.

The same disposable sandbox bounds execution and has no host checkout, credentials,
network, or external actions. The controller validates the fixed summary against
its own evaluation of the approved bytes and the exact approval. Only fixed test
identities, outcomes, pins, and a commit-pinned provenance link are published; no
raw inputs, logs, or worker text. Delivery and outcome are distinct: a confirmed
report can still say `incomplete-evidence` or `code-defect`.

`STATE/verification-reports/` stores independent journals per target kind,
repository, number, revision, and original request comment, with a lock shared
across all requests and revisions of a target. Each binds the exact request,
profile, categories, and fixture. Admission is rechecked before launch, before
POST, and after reading the receipt. The controller confirms only an exact owner
comment matching that request's durable POST intent. GitHub POST is not
conditional on the revision; a concurrent change can leave delivery uncertain.
Reinvoking the same request does not rerun the profile or repost. A distinct
owner request with a fresh key can collect new evidence on the same SHA with its
own journal and receipt; it does not settle an older attempt. For an uncertain
POST, use the recovery rules above with the original, still-current pin and set
`confirm_absent_attempt` in its local configuration only with independent proof of no
comment creation. A failed or interrupted run is not automatically retried. A
CLI exit of zero means the report was delivered, not that the profile passed.
Nothing here changes the source, pushes a branch, opens a PR, dispatches CI,
satisfies a required check, or changes merge authorization. An unbound report
never triggers review.

The `investigation-isolation` CI job logs `TestPackagedVerificationCLI/issue`
and `TestPackagedVerificationCLI/pr` at the tested revision. Both cases use the
packaged `issue-dev verify-evidence`, a synthetic Git repository, and mock
GitHub in the offline guest. They verify that delivery succeeds only after a
separate read finds the report, even when the POST response is lost, and that a
repeat invocation leaves the durable receipt unchanged.

### Same-HEAD review evidence (opt-in)

The PR's existing review status comment gives a fixed-vocabulary explanation
when a review withholds approval. It shows the exact HEAD, review event and
attempt, the criterion, the expected observation and the next responsibility.
An unknown or malformed explanation is shown as unavailable, not guessed. A
reviewer's report does not authorize verification. Old results and Issue-only
verification reports cannot schedule a PR review.

To opt in, the owner maintains `STATE/review-check-policy/OWNER/REPO.tsv` outside
the checkout. Each line has four tab-separated fields: `required`,
`supplemental`, or `release`; the GitHub Actions workflow's GraphQL node ID;
the exact Actions event (such as `pull_request` or `workflow_dispatch`); and the
exact CheckRun job name. Include the complete required-check inventory.
Required jobs must pass in `pull_request` mode. IDD verifies the GitHub Actions
provider, repository and suite commit, and checks that the run belongs to the
current PR at its exact HEAD. It requires a complete check inventory, and does
not combine required jobs from different runs of one workflow. The rollup gives
the workflow's current attempt, not each job's attempt. IDD therefore does not
use required or release jobs from reruns as passing evidence. Unverifiable
required reruns neither trigger CI source repair nor earn repair progress, but a
verified required failure in an independent workflow can still trigger repair.
There are no wildcards or workflow display-name matches. A skipped, pending,
missing, duplicate, or unassociated required check cannot pass this gate.

With this policy, the Go controller can admit ordinary review even if a verified
supplemental or release job on the same HEAD did not pass. Those jobs do not
trigger CI source repair or earn repair progress. An unclassified check can still
block review and retain the legacy failure signal; it is not presumed optional.
Absent, unreadable or invalid policy leaves the legacy aggregate gate in place.
The controller logs why an ordinary CI gate is blocked. Released or rehearsed
outcomes remain separate: a supplemental pass is not release validation, and
evidence-triggered review still requires any configured release checks to pass.
Merge still requires the legacy aggregate check and GitHub's merge gates. This
file does not configure or override branch protection, approvals, or stop records.

After merge and passing `main` CI, apply only in a separately authorized managed
Home Manager generation handover. Verify that the active controller **and** its
PR discovery query come from the new generation. Before resuming scheduling,
the owner should compare the target repo's `STATE/review-check-policy/OWNER/REPO.tsv`
with the applicable protected-branch checks and the read-only Actions/PR metadata
for the exact PR and HEAD. Include explicit rows for every required job and all
other observed workflow/event/job tuples; classify release jobs separately.
Confirm that the active query returns the complete inventory and associations.
Do not run `detect-pr` as a dry run: it can dispatch an authorized worker. An
upgrade or a policy change is not approval and cannot override an existing stop.

The owner can use the same explicit CLI and owner comment described above for
an `evidence-needed` PR status. If a supported diagnosis was held on a check or
policy blocker, the same explicit request can be admitted once the blocker is
cleared. The original diagnosis is preserved and clearing the blocker alone
does not trigger a review. Add `review_event`, `review_attempt` (integer),
and `criterion` to the private config's `request`, and append the same three
space-separated values, in that order, to the original `/agent verify-pr` line.
The only supported criteria are `synthetic-fixture-coverage` and
`synthetic-refusal-control`. Neither proves product behavior or packaged CLI
integration. For other boundaries, use existing verified evidence where it
applies or ask for independent human validation.

After admission, local state is `waiting` until the same request's report is
confirmed and the full synthetic profile passes. Only that exact durable
receipt can make the scheduler select one independent review at the same HEAD.
A new comment alone, a partial or unconfirmed report, time passing, a changed
review attempt or revision, or duplicate evidence does not trigger it. Only a
recorded failure that proves the reviewer did not launch permits a retry, up
to three attempts total. An acknowledged or uncertain launch consumes the
HEAD's slot even if interrupted. A remaining hold requires human input.
Evidence-triggered review never proposes or performs an automatic merge.

## Offline checks

Run these checks without activating Home Manager:

```sh
(cd packages/idd/go && go test -race ./... && go vet ./...)
nix build --no-link .#idd
nix build --no-link .#checks.x86_64-linux.idd-golden \
  .#checks.x86_64-linux.issue-dev-standalone .#checks.x86_64-linux.issue-dev
```

The golden check runs the frozen transcripts against the Bash reference and the
Go package. It also passes Bash-written journals, queued dispatches, and write
receipts to Go in temporary state directories. The tests use fake GitHub and
Pi commands. They do not read or modify the host's IDD state.
