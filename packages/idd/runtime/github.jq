def require($ok): if $ok then . else error("incomplete GitHub response") end;
def text: type == "string" and length > 0;
def oid: text and test("^[0-9a-f]{40}$");
def timestamp: type == "string" and (try (fromdateiso8601 | todateiso8601) catch null) == .;
def pr_number: type == "number" and . >= 1 and . <= 9999999999 and floor == .;
def bool: type == "boolean";
def oneof($values): . as $value | $values | index($value) != null;
def pr_state: oneof(["OPEN", "MERGED", "CLOSED"]);
def nodes:
  require(.pageInfo.hasNextPage == false and (.nodes | type == "array")
    and all(.nodes[]; type == "object")) | .nodes;
def owner: .__typename == "User" and (.login | ascii_downcase) == "ydog-1";
def same_repo: . != null and (ascii_downcase == ($repo | ascii_downcase));
def has_label($name): .labels | nodes | any(.name == $name);
def active_pr: require(.state | pr_state) | .state != "CLOSED";

def repo_name: type == "string" and test("\\A[A-Za-z0-9-]+/[A-Za-z0-9_.-]+\\z");
def issue_state: oneof(["OPEN", "CLOSED"]);
def actor: . == null or ((.__typename | text) and (.login | text));
def count: type == "number" and floor == . and . >= 0;
def full_nodes: . as $conn | nodes | require(length == $conn.totalCount and length <= 100);
def unique_key(f): require((unique_by(f) | length) == length);
def label_names: .labels | full_nodes | map(.name | require(text));
def branch_prs:
  .branchPRs | full_nodes | map(require((.number | pr_number) and (.state | pr_state)
    and has("headRepository") and (.headRefName | text) and (.baseRefName | text) and (.author | actor))
    | select((.headRepository.nameWithOwner | same_repo) and .headRefName == $head)) | unique_key(.number);
def issue($base):
  . as $repository | .issue
  | require(.number == ($number | tonumber) and (.id | text) and (.state | issue_state)
    and has("stateReason") and (.stateReason | oneof([null,"REOPENED","COMPLETED","NOT_PLANNED","DUPLICATE"]))
    and has("parent") and (.parent | . == null or ((.id | text) and (.number | pr_number) and (.repository.nameWithOwner | repo_name)))
    and (.subIssues.totalCount | count) and has("author") and (.author | actor))
  | label_names as $labels
  | (.closedByPullRequestsReferences | full_nodes | map(require((.number | pr_number) and (.state | pr_state)
        and (.repository.nameWithOwner | repo_name))) | unique_key([.repository.nameWithOwner, .number])) as $linked
  | ($repository | branch_prs) as $branch
  | ($branch | map(select((.author | owner) and .baseRefName == $base))) as $managed
  | ([ $managed[] | select(.state == "MERGED") | .number ]) as $merged
  | ([$managed[] | select(.state == "CLOSED")
       | require(.closedAt | timestamp)
       | "\(.number)@\(.closedAt)"] | sort) as $closed
  | (.author | owner) as $owned
  | ($labels | index("agent:autopilot") != null) as $autopilot
  | ($labels | index("agent:investigate") != null) as $investigate
  | ($labels | index("agent:ready") != null) as $ready
  | (($autopilot or $investigate) | not) as $implementation_allowed
  | {eligible: (.state == "OPEN" and $owned and $implementation_allowed and $ready),
     investigation: (if $investigate and $owned and .state == "OPEN" then
                       if $ready or $autopilot then "conflict" else "requested" end
                     else null end),
     owned: $owned, open: (.state == "OPEN"), stateReason: .stateReason, issueId: .id,
     leaf: (.subIssues.totalCount == 0 and $implementation_allowed),
     parent: (if (.parent.repository.nameWithOwner | same_repo) then (.parent | {id,number}) else null end),
     base: $base, hasPR: (($linked | any(active_pr)) or ($branch | any(active_pr))),
     closedImplementationPRs: $closed,
     implementation: (if any($managed[]; .state == "OPEN") then "open"
       elif ($merged | length) > 0 then
         if .state == "CLOSED" and .stateReason == "COMPLETED" and
           any($linked[]; .state == "MERGED" and (.repository.nameWithOwner | same_repo) and
               (.number as $pr | $merged | index($pr) != null)) then "complete" else "merged" end
       elif ($closed | length) > 0 then "closed" else "none" end)};

def queue_numbers: full_nodes | map(.number | require(pr_number)) | unique_key(.) | sort;
def initial_prs:
  .pullRequests | full_nodes | unique_key(.number)
  | map(require((.number | pr_number) and .state == "OPEN" and (.headRefName | text)
      and has("headRepository") and (.headRepository | . == null or (.nameWithOwner | repo_name))
      and has("author") and (.author | actor))
    | select(.headRefName | test("\\Aissue-dev/issue-[1-9][0-9]{0,9}\\z"))
    | select((.author | owner) and (.headRepository == null or (.headRepository.nameWithOwner | same_repo)))
    | .number);

def grants:
  # Require an exact leading section, not a heading inside quoted examples.
  split("\n") | map(sub("\r$"; ""))
  | if .[0] != "## Issue-dev autopilot" or
      ([.[] | select(. == "## Issue-dev autopilot")] | length) != 1 then [] else
      (if .[1] == "" then .[2:] else .[1:] end)
      | (.[1:] | index("```")) as $end
      | if .[0] != "```issue-dev" or $end == null or $end == 0 or $end > 100 or (.[2+$end] // "") != "" then [] else
          .[1:1+$end]
          | if all(.[]; test("\\A- #[1-9][0-9]{0,9}: repo-only\\z")) then
              map(capture("#(?<id>[0-9]+):").id | tonumber)
              | if (unique | length) == length then . else [] end
            else [] end
        end
    end;
def owner_body:
  # An owner edit of unrelated text must not ratify a prior third-party grant.
  require(has("editor") and has("lastEditedAt") and (.includesCreatedEdit | bool))
  | (.userContentEdits | require(.pageInfo.hasPreviousPage == false)
     | full_nodes | require(all(.[]; (.id | text) and (.editedAt | timestamp) and has("editor") and has("deletedAt")))
     | unique_key(.id)) as $edits
  | if ($edits | length) == 0 then
      .editor == null and .lastEditedAt == null and .includesCreatedEdit == false
    else
      (.editor | owner) and .lastEditedAt == ($edits | map(.editedAt) | max)
      and all($edits[]; .deletedAt == null and (.editor | owner))
    end;
def autopilot_parent:
  .issue | require(.number == ($number | tonumber) and (.id | text) and (.state | issue_state)
    and has("author") and (.author | actor))
  | if .state != "OPEN" or (.author | owner | not) then {id: .id, children: []} else
      label_names as $labels
      | if ($labels | index("agent:autopilot")) == null or ($labels | index("agent:investigate")) != null
          or (owner_body | not) then {id: .id, children: []} else
          (.body | require(type == "string") | grants) as $grants
          | (.subIssues | full_nodes | map(require((.id | text) and (.number | pr_number) and (.state | issue_state)
              and has("author") and (.author | actor) and (.repository.nameWithOwner | repo_name)))
            | unique_key(.id) | unique_key([.repository.nameWithOwner, .number])) as $children
          | {id: .id, children: [$children[] | select(.state == "OPEN" and (.author | owner) and
              (.repository.nameWithOwner | same_repo) and (.number as $child | $grants | index($child) != null))
              | {number,id}] | sort_by(.number)}
        end
    end;

def check:
  if .__typename == "CheckRun" then
    require(.status | oneof(["REQUESTED", "QUEUED", "IN_PROGRESS", "COMPLETED", "WAITING", "PENDING"]))
    | if .status != "COMPLETED" then "pending"
      elif .conclusion == "SUCCESS" then "success"
      elif .conclusion | oneof(["NEUTRAL", "SKIPPED"]) then "neutral"
      else require(.conclusion | oneof(["ACTION_REQUIRED", "TIMED_OUT", "CANCELLED", "FAILURE", "STARTUP_FAILURE", "STALE"])) | "failure"
      end
  else
    require(.__typename == "StatusContext" and (.state | oneof(["EXPECTED", "ERROR", "FAILURE", "PENDING", "SUCCESS"])))
    | if .state == "SUCCESS" then "success"
      elif .state | oneof(["ERROR", "FAILURE"]) then "failure"
      else "pending"
      end
  end;

def ci($contexts):
  if . == null then {success: false, failure: false}
  else
    require(.state | oneof(["EXPECTED", "ERROR", "FAILURE", "PENDING", "SUCCESS"]))
    | ($contexts | map(check)) as $checks
    | {success: (.state == "SUCCESS" and any($checks[]; . == "success")
        and all($checks[]; . == "success" or . == "neutral")),
       failure: (any($checks[]; . == "failure") and all($checks[]; . != "pending"))}
  end;

def ci_infra_candidate:
  # A cancelled run is only a candidate. REST must confirm the runner and
  # annotation belong to this exact job before changing any repair signal.
  map(select(check == "failure"))
  | if length == 1 then
      .[0] | select(.__typename == "CheckRun" and .conclusion == "CANCELLED"
          and (.name | text) and .checkSuite.app.databaseId == 15368
          and .checkSuite.app.slug == "github-actions")
      | .name as $name
      | (.resourcePath | strings | split("/")) as $check_path
      | (.detailsUrl | strings | split("/"))
      | select(length == 10 and .[:3] == ["https:", "", "github.com"]
          and (.[3:5] | join("/") | same_repo)
          and .[5:7] == ["actions", "runs"] and .[8] == "job"
          and ([.[7], .[9]] | all(.[]; test("\\A[1-9][0-9]{0,14}\\z")))
          and ($check_path | length) == 5 and $check_path[0] == ""
          and ($check_path[1:3] | join("/") | same_repo)
          and $check_path[3] == "runs" and $check_path[4] == .[9])
      | {run: .[7], job: .[9], name: $name}
    else empty end;

def check_evidence:
  # The shared account can set commit statuses and resolve review threads. Neither proves progress.
  map(select(.__typename == "CheckRun" and (.name | text))
      | {name, provider: (try .checkSuite.app.id catch null),
         outcome: (if .status == "COMPLETED" then .conclusion else null end)})
  | group_by(.name)
  # A row with no provider could be another instance of any same-name check.
  | map(select(all(.[]; .provider | text)) | group_by(.provider)[] | select(length == 1) | .[0]
        | {id: (["CheckRun", .provider, .name] | tojson), outcome})
  | {failedChecks: ([.[] | select(.outcome == "FAILURE") | .id] | sort),
     passedChecks: ([.[] | select(.outcome == "SUCCESS") | .id] | sort),
     cancelledChecks: ([.[] | select(.outcome == "CANCELLED") | .id] | sort)};

def review_check($result):
  .checkSuite as $suite
  | ($suite.workflowRun.event // null) as $mode
  | ($suite.matchingPullRequests // {}) as $prs
  | {workflow: (if $suite.app.databaseId == 15368 and $suite.app.slug == "github-actions"
                then $suite.workflowRun.workflow.id else null end),
     mode: $mode, job: .name, outcome: check,
     prMatched: ($mode == "pull_request" and $prs.pageInfo.hasNextPage == false
       and ($prs.nodes | type == "array" and length == 1)
       and $prs.nodes[0].number == $result.number and $prs.nodes[0].headRefOid == $result.head
       and ($prs.nodes[0].repository.nameWithOwner | if type == "string" then same_repo else false end))};

def check_key: [.workflow, .mode, .job];
def rule_key: [.Workflow, .Mode, .Job];
def required_evidence_id: (["RequiredActionsJob"] + .key) | tojson;

def classify_check($result; $rules):
  . as $context | review_check($result) as $row
  | .checkSuite as $suite | $suite.workflowRun as $run
  | ($rules[($row | check_key | tojson)] // null) as $class
  | {key: ($row | check_key), outcome: $row.outcome, class: $class, id: .id,
     run: [$run.id, $run.runAttempt], context: $context,
     problem: (if $row.workflow == null then "unknown-provider"
       elif $class == null then "unclassified-check"
       elif ((try ((.id | text) and ($run.id | text) and ($run.runAttempt | count and . > 0)
           and ($run.createdAt | timestamp) and ($result.repositoryId | text)
           and $suite.repository.id == $result.repositoryId
           and ($suite.repository.nameWithOwner | if type == "string" then same_repo else false end)
           and $suite.commit.oid == $result.head) catch false) | not) then "run-association-unverified"
       elif $row.mode == "pull_request" and ((try ($row.prMatched
           and $suite.branch.name == $result.headRef and ($result.createdAt | timestamp)
           and $run.createdAt >= $result.createdAt and ($result.prId | text)
           and $suite.matchingPullRequests.totalCount == 1
           and $suite.matchingPullRequests.nodes[0].id == $result.prId
           and $suite.matchingPullRequests.nodes[0].repository.id == $result.repositoryId) catch false) | not)
         then "pr-association-unverified"
       else null end)};

def workflow_key: .key[:2];
def outside_reruns($reruns): workflow_key as $workflow | all($reruns[]; . != $workflow);
def unambiguous_run:
  group_by(workflow_key) | all(.[]; (unique_by(.run) | length) == 1);

def ordinary_ci($result; $rollup; $contexts; $legacy):
  if $checkPolicy.Rules == null then
    {ci: $legacy, contexts: $contexts, evidence: ($contexts | check_evidence),
     report: {blockers: [$checkPolicy.Reason], release: "unavailable"}}
  elif ($rollup.contexts | .pageInfo.hasNextPage != false or .totalCount != ($contexts | length)
      or (.nodes | type != "array" or length > 100 or any(.[]; type != "object"))) then
    {ci: {success: false, failure: false}, contexts: [], evidence: ([] | check_evidence),
     report: {blockers: ["inventory-incomplete"], release: "unavailable"}}
  else
    ($checkPolicy.Rules | map({key: (rule_key | tojson), value: .Class}) | from_entries) as $rules
    | [$contexts[] | classify_check($result; $rules)] as $rows
    | ($rows | group_by(.key)) as $groups
    | ($groups | map(select(length == 1 and .[0].problem == null) | .[0])) as $identified
    | ([$identified[] | select(.class == "required")]) as $required
    | ([$identified[] | select(.class == "release")]) as $release
    | ([$checkPolicy.Rules[] | select(.Class == "required") | rule_key] - [$required[].key]) as $missing
    | ([$checkPolicy.Rules[] | select(.Class == "release") | rule_key]) as $expected_release
    # runAttempt is the workflow's current attempt, not each check's attempt.
    # A partial rerun can retain older jobs while reporting the latest attempt
    # on every row. Hold review, and keep that workflow's unverified failures
    # and pending jobs out of repair decisions for independent workflows.
    | ([$rows[] | select(.class == "required" and .problem == null and .run[1] > 1) | workflow_key] | unique) as $required_reruns
    | ($required | map(select(outside_reruns($required_reruns)))) as $verified_required
    | ([ $rows[].problem | select(. != null) ]
       + [select(any($groups[]; length != 1) or ($rows | map(.id) | map(select(. != null)) | length != (unique | length))) | "duplicate-check"]
       + [select($required | unambiguous_run | not) | "ambiguous-required-run"]
       + [select($missing != []) | "required-check-missing"]
       + [select($rollup.state != "SUCCESS" and all($rows[]; .outcome == "success" or .outcome == "neutral"))
          | "rollup-disagreement"] | unique) as $unverified
    | ($rows | map(select(outside_reruns($required_reruns) and (.problem != null or .class == "required")) | .context)) as $eligible
    | {ci: {success: ($unverified == [] and $required_reruns == [] and all($required[]; .outcome == "success")),
            failure: (any($eligible[]; check == "failure") and all($eligible[]; check != "pending"))},
       contexts: $eligible,
       # Do not credit a legacy display-name match as exact workflow/job progress.
       evidence: {failedChecks: [select($unverified == []) | $verified_required[] | select(.context.conclusion == "FAILURE") | required_evidence_id] | sort,
                  passedChecks: [select($unverified == []) | $verified_required[] | select(.outcome == "success") | required_evidence_id] | sort,
                  cancelledChecks: [select($unverified == []) | $verified_required[] | select(.context.conclusion == "CANCELLED") | required_evidence_id] | sort},
       report: {blockers: ($unverified
                 + [select($required_reruns != []) | "required-rerun-attempt-unverified"]
                 + [$verified_required[] | select(.outcome != "success") | "required-check-\(.outcome)"] | unique),
                release: (if $expected_release == [] then "not-configured"
                  elif any($release[]; .run[1] > 1) then "rerun-attempt-unverified"
                  elif ($expected_release - [$release[] | select(.outcome == "success") | .key]) == []
                    and ($release | unambiguous_run) then "passing" else "not-passing" end),
                supplemental: ([$rows[] | select(.class == "supplemental" and .problem == null) | .outcome] | unique)}}
  end;

def comment_fields:
  require((.id | text) and (.createdAt | text) and (.body | type == "string")
    and (.isMinimized | bool) and has("lastEditedAt"));
def visible_owner_comment: select((.author | owner) and (.isMinimized | not));
def comment: comment_fields | visible_owner_comment;
def repair_owner_comments:
  map(select(.author | owner)
      | (.body | split("\n") | first | sub("\r$"; "")
          | capture("\\A/agent retry-repair (?<head>[a-f0-9]{40})\\z").head) as $head
      | require((.createdAt | timestamp) and (.lastEditedAt | . == null or timestamp))
      | {id, head: $head, createdAt, eligible: ((.isMinimized | not) and .lastEditedAt == null)})
  | unique_key(.id) | sort_by(.id);
def stamp: [.id, (.lastEditedAt // .createdAt)];
def command($verb): .body | test("^/agent " + $verb + "[ \\t]*(\\r?\\n|$)");
def implementation: .body | contains("<!-- issue-dev:implementation -->");
def implementation_reply: .replyTo != null and implementation;
def actionable_feedback:
  (implementation or command("fix") or command("re-review") or (.body | test("^\\s*$"))) | not;
def unanswered:
  reduce (sort_by(.lastEditedAt // .createdAt)[]) as $comment ([];
    if $comment | implementation_reply then [] else . + [$comment] end);
def linked_issue:
  (.closingIssuesReferences | nodes) as $refs
  | if ($refs | length) == 1 and
      ($refs[0].repository.nameWithOwner | same_repo) and ($refs[0].author | owner)
    then $refs[0] | require((.number | type == "number" and . > 0 and floor == .) and (.state | oneof(["OPEN", "CLOSED"])))
    else null end;

def signals($result):
  require((.mergeable | oneof(["MERGEABLE", "CONFLICTING", "UNKNOWN"])) and
    (.mergeStateStatus | oneof(["DIRTY", "UNKNOWN", "BLOCKED", "BEHIND", "UNSTABLE", "HAS_HOOKS", "CLEAN"])) and
    has("reviewDecision") and (.reviewDecision | oneof([null, "APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED"])))
  | (.commits.nodes | require(type == "array" and length == 1) | .[0].commit
    | require(.oid == $result.head and (.committedDate | text) and has("statusCheckRollup"))) as $commit
  | $commit.statusCheckRollup as $rollup
  | ($rollup | if . == null then []
      elif $checkPolicy.Rules == null then .contexts | . as $conn | nodes
        | require(($conn | has("totalCount") | not) or length == $conn.totalCount)
      else .contexts.nodes | if type == "array" and all(.[]; type == "object") then . else [] end
      end) as $contexts
  | (if $checkPolicy.Rules != null and ($rollup.contexts.pageInfo.hasNextPage != false
        or $rollup.contexts.totalCount != ($contexts | length)) then {success: false, failure: false}
      else ($rollup | ci($contexts)) end) as $legacy
  | ordinary_ci($result; $rollup; $contexts; $legacy) as $ordinary
  | $ordinary.ci as $ci
  | (.mergeable == "CONFLICTING" or (.mergeStateStatus | oneof(["DIRTY", "BEHIND"]))) as $needs_base
  | (.comments | nodes | map(comment_fields)) as $conversation
  | ($conversation | map(visible_owner_comment)) as $top
  | (.reviewThreads | nodes | map(require((.id | text) and (.isResolved | bool))
      | .comments |= (nodes | map(require(has("replyTo") and (.state | oneof(["PENDING", "SUBMITTED"])))
        | select(.state == "SUBMITTED") | comment)))) as $threads
  | ($threads | map(.comments |= unanswered)) as $unanswered
  | [$unanswered[] | select(.isResolved | not) | .comments[]
      | select(actionable_feedback) | stamp] as $feedback
  | [$top[], $unanswered[].comments[] | select((implementation | not) and command("fix")
      and (.lastEditedAt // .createdAt) >= $commit.committedDate) | stamp] as $fix
  | [$top[], $threads[].comments[] | select((implementation | not) and command("re-review")
      and (.lastEditedAt // .createdAt) >= $commit.committedDate) | stamp] as $rereview
  | [$threads[].comments[] | select(implementation_reply) | stamp] as $replies
  # Own tagged thread resolution changes the merge gate, not the review event.
  | [$threads[] | select(.isResolved and (.comments[0].body // "" | contains("<!-- issue-dev:review -->") | not)) | .id] as $resolved
  | $ordinary.evidence as $evidence
  | ($result | del(.createdAt)) + (if $checkPolicy != null then {ordinaryCI: $ordinary.report} else {} end) + {
      reviewChecks: [$contexts[] | review_check($result)],
      repairEvidence: ($evidence | del(.cancelledChecks)),
      repairNonPassingChecks: $evidence.cancelledChecks,
      repairFindingIDs: [$feedback[][0]] | unique,
      repairReplies: [$threads[].comments[] | select(implementation_reply and (.replyTo.id | text))
                      | {id, target: .replyTo.id}] | unique,
      repairOwnerComments: ($conversation | repair_owner_comments),
      ciInfraCandidate: (if (.isDraft | not) and $ci.failure then ($ordinary.contexts | ci_infra_candidate) // null else null end),
      repair: (if .isDraft then
                 if ($fix | length) > 0 then [$result.head, ($fix | unique)] else null end
               elif ($feedback + $fix | length) > 0 or $ci.failure or $needs_base then
                 [$result.head, ($feedback + $fix | unique), $ci.failure, (if $needs_base then $result.baseOid else null end)]
               else null end),
      review: (if (.isDraft | not) and $ci.success and .mergeable == "MERGEABLE"
                  and (.mergeStateStatus | oneof(["DIRTY", "BEHIND", "UNKNOWN"]) | not)
               then [$result.head, $result.baseOid, $result.linkedIssue, ($rereview + $replies | unique),
                     ($resolved | sort), .reviewDecision == "APPROVED"] else null end),
      # The narrower gate never waives the legacy merge gate or GitHub protection.
      mergeReady: ((.isDraft | not) and $legacy.success and $ci.success and .mergeable == "MERGEABLE"
        and .mergeStateStatus == "CLEAN" and $result.issueState == "OPEN"
        and $result.prBaseOid == $result.baseOid
        and ($fix | length) == 0 and all($threads[]; .isResolved)
        and (.reviewDecision | oneof([null, "APPROVED"])))
    };

def pr:
  require((.number | pr_number) and (.repository.nameWithOwner | same_repo)
    and (.state | pr_state) and (.isDraft | bool)
    and (.headRefOid | oid) and (.baseRefOid | oid) and (.baseRefName | text) and (.headRefName | text))
  | (.repository.defaultBranchRef | require((.name | text) and (.target.oid | oid))) as $default
  # The live tip is only the PR's checkout base if the branch names match.
  | ((.author | owner) and (.headRepository.nameWithOwner | same_repo) and .baseRefName == $default.name) as $local
  | (if $local then linked_issue else null end) as $linked
  | (if $linked != null and .headRefName == "issue-dev/issue-\($linked.number)" then $linked.number else null end) as $issue
  | ($local and (has_label("agent:review") or $issue != null)) as $trusted
  | {number: .number, repositoryId: .repository.id, prId: .id, issueId: $linked.id,
     trusted: $trusted, issue: $issue, linkedIssue: (if $trusted then $linked.number else null end),
     issueState: (if $trusted then $linked.state else null end),
     head: .headRefOid, base: .baseRefName, headRef: .headRefName,
     prBaseOid: .baseRefOid, baseOid: (if .baseRefName == $default.name then $default.target.oid else null end),
     state: .state, draft: .isDraft, repair: null, review: null, mergeReady: false} as $result
  | if $result.trusted and .state == "OPEN" then signals($result + {createdAt: .createdAt}) else $result end;

require(length == 1) | .[0]
| if $kind == "pr-candidate" then
    require(.state == "OPEN") | pr
  else
    require((has("errors") | not) or .errors == [])
    | .data.repository
    | if $kind == "pr" then
        .pullRequest | require((.number | tostring) == $number) | pr
      else
        require(.nameWithOwner | same_repo)
        | if $kind == "initial-queue" then {ready: (.ready | queue_numbers), parents: (.parents | queue_numbers)}
          elif $kind == "investigation-queue" then .issues | queue_numbers
          elif $kind == "initial-prs" then initial_prs
          elif $kind == "autopilot-parent" then autopilot_parent
          else
            (.defaultBranchRef.name | require(text)) as $base
            | if $kind == "issue" then issue($base)
              else
                branch_prs | map(select((.author | owner) and .baseRefName == $base and .state == "MERGED")
                  | .number) | max // ""
              end
          end
      end
  end
