def require($ok): if $ok then . else error("incomplete GitHub response") end;
def text: type == "string" and length > 0;
def oid: text and test("^[0-9a-f]{40}$");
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

def branch_prs:
  .branchPRs | nodes | map(require((.state | pr_state) and has("headRepository") and (.headRefName | text))
    | select((.headRepository.nameWithOwner | same_repo) and .headRefName == $head));
def issue($base):
  . as $repository | .issue
  | require(.state | oneof(["OPEN", "CLOSED"]))
  | has_label("agent:ready") as $ready
  | (.closedByPullRequestsReferences | nodes | map(active_pr) | any) as $linked
  | ($repository | branch_prs | map(active_pr) | any) as $branched
  | {eligible: (.state == "OPEN" and (.author | owner) and $ready),
     base: $base, hasPR: ($linked or $branched)};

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

def ci:
  if . == null then {success: false, failure: false}
  else
    require(.state | oneof(["EXPECTED", "ERROR", "FAILURE", "PENDING", "SUCCESS"]))
    | (.contexts | nodes | map(check)) as $checks
    | {success: (.state == "SUCCESS" and any($checks[]; . == "success")
        and all($checks[]; . == "success" or . == "neutral")),
       failure: (any($checks[]; . == "failure") and all($checks[]; . != "pending"))}
  end;

def comment:
  require((.id | text) and (.createdAt | text) and (.body | type == "string")
    and (.isMinimized | bool) and has("lastEditedAt"))
  | select((.author | owner) and (.isMinimized | not));
def stamp: [.id, (.lastEditedAt // .createdAt)];
def command($verb): .body | test("^/agent " + $verb + "[ \\t]*(\\r?\\n|$)");
def implementation: .body | contains("<!-- issue-dev:implementation -->");
def implementation_reply: .replyTo != null and implementation;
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
  | ($commit.statusCheckRollup | ci) as $ci
  | (.mergeable == "CONFLICTING" or (.mergeStateStatus | oneof(["DIRTY", "BEHIND"]))) as $needs_base
  | (.comments | nodes | map(comment)) as $top
  | (.reviewThreads | nodes | map(require((.id | text) and (.isResolved | bool))
      | .comments |= (nodes | map(require(has("replyTo") and (.state | oneof(["PENDING", "SUBMITTED"])))
        | select(.state == "SUBMITTED") | comment)))) as $threads
  | ($threads | map(.comments |= unanswered)) as $unanswered
  | [$unanswered[] | select(.isResolved | not) | .comments[]
      | select((implementation or command("fix") or command("re-review") or (.body | test("^\\s*$"))) | not) | stamp] as $feedback
  | [$top[], $unanswered[].comments[] | select((implementation | not) and command("fix")
      and (.lastEditedAt // .createdAt) >= $commit.committedDate) | stamp] as $fix
  | [$top[], $threads[].comments[] | select((implementation | not) and command("re-review")
      and (.lastEditedAt // .createdAt) >= $commit.committedDate) | stamp] as $rereview
  | [$threads[].comments[] | select(implementation_reply) | stamp] as $replies
  # Own tagged thread resolution changes the merge gate, not the review event.
  | [$threads[] | select(.isResolved and (.comments[0].body // "" | contains("<!-- issue-dev:review -->") | not)) | .id] as $resolved
  | $result + {
      repair: (if .isDraft then
                 if ($fix | length) > 0 then [$result.head, ($fix | unique)] else null end
               elif ($feedback + $fix | length) > 0 or $ci.failure or $needs_base then
                 [$result.head, ($feedback + $fix | unique), $ci.failure, (if $needs_base then $result.baseOid else null end)]
               else null end),
      review: (if (.isDraft | not) and $ci.success and .mergeable == "MERGEABLE"
                  and (.mergeStateStatus | oneof(["DIRTY", "BEHIND", "UNKNOWN"]) | not)
               then [$result.head, $result.baseOid, $result.linkedIssue, ($rereview + $replies | unique),
                     ($resolved | sort), .reviewDecision == "APPROVED"] else null end),
      mergeReady: ((.isDraft | not) and $ci.success and .mergeable == "MERGEABLE"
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
  | {number: .number, trusted: $trusted, issue: $issue, linkedIssue: (if $trusted then $linked.number else null end),
     issueState: (if $trusted then $linked.state else null end),
     head: .headRefOid, base: .baseRefName, headRef: .headRefName,
     prBaseOid: .baseRefOid, baseOid: (if .baseRefName == $default.name then $default.target.oid else null end),
     state: .state, draft: .isDraft, repair: null, review: null, mergeReady: false} as $result
  | if $result.trusted and .state == "OPEN" then signals($result) else $result end;

require(length == 1) | .[0]
| if $kind == "pr-candidate" then
    require(.state == "OPEN") | pr
  else
    require((has("errors") | not) or .errors == [])
    | .data.repository
    | if $kind == "pr" then
        .pullRequest | require((.number | tostring) == $number) | pr
      else
        (.defaultBranchRef.name | require(text)) as $base
        | if $kind == "issue" then issue($base)
          else
            branch_prs | map(select((.author | owner) and .baseRefName == $base and .state == "MERGED")
              | .number | require(type == "number" and . > 0 and floor == .)) | max // ""
          end
      end
  end
